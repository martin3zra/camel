package camel

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// schemaDumpFile is the migration filename written by camel dump --prune. It
// sorts before any timestamp-prefixed migration so it runs first on a fresh DB.
const schemaDumpFile = "00000000000000_schema_dump.sql"

type Runner struct {
	Config Config
	Dir    string
	DB     *sql.DB

	// FS, when set, is where migrations are read from instead of Dir on disk. Its root is the
	// migrations directory itself (use fs.Sub on an embed.FS). Dump is not supported with an FS.
	FS fs.FS

	// ownsDB is true when NewRunner opened DB; Close then closes it. A caller-supplied handle
	// (NewRunnerWithDB) stays open: its owner closes it.
	ownsDB bool
}

type MigrationStatus struct {
	Name    string
	Applied bool
}

func NewRunner(cfg Config, dir string) (*Runner, error) {
	driver := normalizeDriver(cfg.DB.Driver)
	db, err := sql.Open(driver, cfg.DB.Source)
	if err != nil {
		return nil, err
	}
	return &Runner{Config: cfg, Dir: dir, DB: db, ownsDB: true}, nil
}

// NewRunnerWithDB runs migrations on a database the caller already opened, reading them from fsys
// (typically an embed.FS narrowed with fs.Sub). cfg.DB.Driver must name the dialect ("sqlite",
// "postgres", ...); cfg.DB.Source is ignored. The runner never closes db.
func NewRunnerWithDB(cfg Config, db *sql.DB, fsys fs.FS) (*Runner, error) {
	if db == nil {
		return nil, fmt.Errorf("camel: NewRunnerWithDB: nil *sql.DB")
	}
	if fsys == nil {
		return nil, fmt.Errorf("camel: NewRunnerWithDB: nil fs.FS")
	}
	return &Runner{Config: cfg, DB: db, FS: fsys}, nil
}

// list returns the migrations from the FS when one is set, else from Dir.
func (r *Runner) list() ([]Migration, error) {
	if r.FS != nil {
		return ListMigrationsFS(r.Config, r.FS)
	}
	return ListMigrations(r.Config, r.Dir)
}

// load reads one migration by file name from the FS or from Dir.
func (r *Runner) load(name string) (Migration, error) {
	if r.FS != nil {
		return LoadMigrationFS(r.FS, name)
	}
	return LoadMigration(filepath.Join(r.Dir, r.Config.Migration.Directory, name))
}

func (r *Runner) Close() error {
	if r.DB == nil || !r.ownsDB {
		return nil
	}
	return r.DB.Close()
}

func (r *Runner) EnsureRepository() error {
	_, err := r.DB.Exec(repositorySQL(r.Config))
	return err
}

func (r *Runner) Migrate(pretend bool) error {
	migrations, err := r.list()
	if err != nil {
		return err
	}
	if pretend {
		// Pretend is read-only: show the SQL for pending migrations only, and
		// never create the tracking table. If the table doesn't exist yet,
		// nothing has been applied, so treat every migration as pending.
		applied, err := r.applied()
		if err != nil {
			applied = map[string]bool{}
		}
		for _, migration := range migrations {
			if applied[migration.Name] {
				continue
			}
			statements, err := StatementsFor(migration, DirectionUp, r.Config.DB.Driver)
			if err != nil {
				return err
			}
			printStatements(migration.Name, statements)
		}
		return nil
	}

	if err := r.EnsureRepository(); err != nil {
		return err
	}
	applied, err := r.applied()
	if err != nil {
		return err
	}

	// All migrations applied in this run share one batch number, so a later
	// `rollback` reverses them as a unit.
	batch, err := r.nextBatch()
	if err != nil {
		return err
	}

	for _, migration := range migrations {
		if applied[migration.Name] {
			continue
		}
		statements, err := StatementsFor(migration, DirectionUp, r.Config.DB.Driver)
		if err != nil {
			return err
		}
		if err := r.execAll(statements); err != nil {
			return fmt.Errorf("%s: %w", migration.Name, err)
		}
		if err := r.record(migration.Name, batch); err != nil {
			return err
		}
		fmt.Printf("Migrated %s\n", migration.Name)
	}
	return nil
}

// MigrateDryRun runs every pending migration's up statements against the
// real, configured database — inside a single transaction that is always
// rolled back — to catch failures that depend on the database's actual
// current state (a column that already exists, a NOT NULL column added to a
// table that already has rows, a foreign key whose target isn't really
// there). camel plan can't see any of that: it only renders SQL from the
// DSL, it never touches a connection. Nothing is committed and nothing is
// recorded in the tracking table, regardless of outcome.
//
// Pending migrations run in order on one shared transaction (not one
// transaction per migration) so a later migration sees the tables/columns
// earlier ones in the same batch would have created — matching what a real
// `migrate` run would leave in place, right up until the final rollback.
//
// MySQL is refused unconditionally: its DDL statements auto-commit, so a
// transaction rollback would not undo them — a "dry run" there would apply
// the changes for real while leaving the tracking table (and therefore a
// later `camel migrate`) out of sync with what actually happened.
func (r *Runner) MigrateDryRun() error {
	if normalizeDriver(r.Config.DB.Driver) == "mysql" {
		return fmt.Errorf("dry-run is not supported on mysql: its DDL statements auto-commit, so a rolled-back transaction can't undo them — run against a disposable copy of the database with a real `camel migrate` instead")
	}

	migrations, err := r.list()
	if err != nil {
		return err
	}
	if err := r.EnsureRepository(); err != nil {
		return err
	}
	applied, err := r.applied()
	if err != nil {
		return err
	}

	var pending []Migration
	for _, migration := range migrations {
		if !applied[migration.Name] {
			pending = append(pending, migration)
		}
	}
	if len(pending) == 0 {
		fmt.Println("Nothing to validate — no pending migrations.")
		return nil
	}

	tx, err := r.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, migration := range pending {
		statements, err := StatementsFor(migration, DirectionUp, r.Config.DB.Driver)
		if err != nil {
			return fmt.Errorf("%s: %w", migration.Name, err)
		}
		for _, statement := range statements {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err := tx.Exec(statement); err != nil {
				return fmt.Errorf("%s: %w", migration.Name, err)
			}
		}
		fmt.Printf("OK   %s\n", migration.Name)
	}
	fmt.Println("Dry run passed — no changes were committed.")
	return nil
}

// RollbackOptions controls how many applied migrations Rollback reverses.
//
// With the zero value, Rollback reverses the most recent batch (every migration
// sharing the highest batch number), matching the grouping that a single
// `migrate` run records. Steps overrides that to reverse exactly the last N
// applied migrations regardless of batch. All reverses everything (reset).
type RollbackOptions struct {
	Steps   int  // reverse the last N migrations; 0 means "last batch"
	All     bool // reverse every applied migration; overrides Steps
	Pretend bool // print SQL without executing
}

// AppliedMigration is one recorded row in the migration tracking table.
type AppliedMigration struct {
	Name  string
	Batch int
}

func (r *Runner) Rollback(opts RollbackOptions) error {
	if err := r.EnsureRepository(); err != nil {
		return err
	}
	applied, err := r.appliedList()
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Println("Nothing to rollback.")
		return nil
	}

	targets := selectRollbackTargets(applied, opts)
	for _, target := range targets {
		migration, err := r.load(target.Name)
		if err != nil {
			return err
		}
		statements, err := StatementsFor(migration, DirectionDown, r.Config.DB.Driver)
		if err != nil {
			return err
		}
		if opts.Pretend {
			printStatements(migration.Name, statements)
			continue
		}
		if err := r.execAll(statements); err != nil {
			return fmt.Errorf("%s: %w", target.Name, err)
		}
		if err := r.remove(target.Name); err != nil {
			return err
		}
		fmt.Printf("Rolled back %s\n", target.Name)
	}
	return nil
}

// Reset rolls back every applied migration, newest first.
func (r *Runner) Reset(pretend bool) error {
	return r.Rollback(RollbackOptions{All: true, Pretend: pretend})
}

// selectRollbackTargets picks which applied migrations to reverse, given the
// full applied list ordered newest-first (batch DESC, migration DESC).
func selectRollbackTargets(applied []AppliedMigration, opts RollbackOptions) []AppliedMigration {
	if opts.All {
		return applied
	}
	if opts.Steps > 0 {
		if opts.Steps >= len(applied) {
			return applied
		}
		return applied[:opts.Steps]
	}
	// Default: the most recent batch.
	lastBatch := applied[0].Batch
	var targets []AppliedMigration
	for _, m := range applied {
		if m.Batch != lastBatch {
			break
		}
		targets = append(targets, m)
	}
	return targets
}

// Dump writes the SQL for all applied migrations to schema.sql at the project
// root. With prune=true it also squashes: applied migration files are deleted,
// a 00000000000000_schema_dump.sql is written into the migrations directory
// (so `camel migrate` on a fresh DB runs it automatically), and the tracking
// table is reset so only the dump is recorded as applied.
func (r *Runner) Dump(prune bool) error {
	if r.FS != nil {
		return fmt.Errorf("camel: Dump writes files and is not supported with an fs.FS runner")
	}
	if err := r.EnsureRepository(); err != nil {
		return err
	}

	migrations, err := r.list()
	if err != nil {
		return err
	}
	appliedSet, err := r.applied()
	if err != nil {
		return err
	}

	// Collect SQL from applied migrations in chronological order, skipping any
	// previous dump file so we don't double-include it.
	var allStatements []string
	for _, migration := range migrations {
		if migration.Name == schemaDumpFile || !appliedSet[migration.Name] {
			continue
		}
		stmts, err := StatementsFor(migration, DirectionUp, r.Config.DB.Driver)
		if err != nil {
			return err
		}
		allStatements = append(allStatements, stmts...)
	}

	// Write schema.sql at the project root — human-readable reference.
	schemaPath := filepath.Join(r.Dir, "schema.sql")
	if err := os.WriteFile(schemaPath, []byte(schemaSQL(allStatements, r.Config.DB.Driver, false)), 0644); err != nil {
		return err
	}
	fmt.Println("Schema written to schema.sql")

	if !prune {
		return nil
	}

	migDir := filepath.Join(r.Dir, r.Config.Migration.Directory)

	// Delete applied migration files; keep pending ones.
	var deleted int
	for _, migration := range migrations {
		if migration.Name == schemaDumpFile || !appliedSet[migration.Name] {
			continue
		}
		if err := os.Remove(migration.Path); err != nil {
			return fmt.Errorf("prune %s: %w", migration.Name, err)
		}
		deleted++
	}

	// Write the schema dump as a plain SQL migration so `camel migrate` on a
	// fresh DB applies it automatically without any special detection.
	dumpPath := filepath.Join(migDir, schemaDumpFile)
	if err := os.WriteFile(dumpPath, []byte(schemaSQL(allStatements, r.Config.DB.Driver, true)), 0644); err != nil {
		return err
	}

	// Reset tracking: clear all records, mark only the dump as applied.
	if _, err := r.DB.Exec(fmt.Sprintf("DELETE FROM %s", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table))); err != nil {
		return err
	}
	if err := r.record(schemaDumpFile, 1); err != nil {
		return err
	}

	fmt.Printf("Pruned %d migration file(s) → %s\n", deleted, schemaDumpFile)
	return nil
}

func schemaSQL(statements []string, driver string, forMigration bool) string {
	var b strings.Builder
	b.WriteString("-- Camel schema dump\n")
	fmt.Fprintf(&b, "-- Driver:    %s\n", driver)
	fmt.Fprintf(&b, "-- Generated: %s\n", time.Now().UTC().Format("2006-01-02 15:04:05 UTC"))
	if forMigration {
		b.WriteString("-- Applied automatically by `camel migrate` on a fresh database.\n")
	} else {
		b.WriteString("-- Human reference. Run `camel dump --prune` to squash migrations.\n")
	}
	b.WriteString("\n")
	for _, stmt := range statements {
		b.WriteString(stmt)
		b.WriteString("\n")
	}
	return b.String()
}

func (r *Runner) Status() ([]MigrationStatus, error) {
	if err := r.EnsureRepository(); err != nil {
		return nil, err
	}
	migrations, err := r.list()
	if err != nil {
		return nil, err
	}
	applied, err := r.applied()
	if err != nil {
		return nil, err
	}

	statuses := make([]MigrationStatus, 0, len(migrations))
	for _, migration := range migrations {
		statuses = append(statuses, MigrationStatus{Name: migration.Name, Applied: applied[migration.Name]})
	}
	return statuses, nil
}

func (r *Runner) execAll(statements []string) error {
	tx, err := r.DB.Begin()
	if err != nil {
		return err
	}
	for _, statement := range statements {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := tx.Exec(statement); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (r *Runner) applied() (map[string]bool, error) {
	rows, err := r.DB.Query(fmt.Sprintf("SELECT migration FROM %s", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		result[name] = true
	}
	return result, rows.Err()
}

// appliedList returns every recorded migration newest-first (batch DESC,
// migration DESC), which is the order rollback walks.
func (r *Runner) appliedList() ([]AppliedMigration, error) {
	query := fmt.Sprintf("SELECT migration, batch FROM %s ORDER BY batch DESC, migration DESC", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table))
	rows, err := r.DB.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []AppliedMigration
	for rows.Next() {
		var m AppliedMigration
		if err := rows.Scan(&m.Name, &m.Batch); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func (r *Runner) record(name string, batch int) error {
	query := fmt.Sprintf("INSERT INTO %s (migration, batch) VALUES (%s, %s)", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table), placeholder(r.Config.DB.Driver, 1), placeholder(r.Config.DB.Driver, 2))
	_, err := r.DB.Exec(query, name, batch)
	return err
}

func (r *Runner) remove(name string) error {
	query := fmt.Sprintf("DELETE FROM %s WHERE migration = %s", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table), placeholder(r.Config.DB.Driver, 1))
	_, err := r.DB.Exec(query, name)
	return err
}

func (r *Runner) nextBatch() (int, error) {
	query := fmt.Sprintf("SELECT COALESCE(MAX(batch), 0) + 1 FROM %s", quoteIdent(r.Config.DB.Driver, r.Config.Migration.Table))
	var batch int
	err := r.DB.QueryRow(query).Scan(&batch)
	return batch, err
}

func repositorySQL(cfg Config) string {
	table := quoteIdent(cfg.DB.Driver, cfg.Migration.Table)
	switch cfg.DB.Driver {
	case "mysql":
		return fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (migration VARCHAR(255) PRIMARY KEY, batch INTEGER NOT NULL, applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)", table)
	case "sqlite":
		return fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (migration TEXT PRIMARY KEY, batch INTEGER NOT NULL, applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)", table)
	case "mssql", "sqlserver":
		return fmt.Sprintf("IF NOT EXISTS (SELECT * FROM sysobjects WHERE name='%s' AND xtype='U') CREATE TABLE %s (migration NVARCHAR(255) PRIMARY KEY, batch INT NOT NULL, applied_at DATETIME NOT NULL DEFAULT GETDATE())", cfg.Migration.Table, table)
	default:
		return fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (migration VARCHAR(255) PRIMARY KEY, batch INTEGER NOT NULL, applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)", table)
	}
}

func placeholder(driver string, index int) string {
	switch driver {
	case "postgres":
		return fmt.Sprintf("$%d", index)
	case "mssql", "sqlserver":
		// The sqlserver driver uses named parameters (@p1, @p2, ...).
		return fmt.Sprintf("@p%d", index)
	default:
		return "?"
	}
}

func normalizeDriver(driver string) string {
	switch driver {
	case "postgres", "postgresql":
		return "postgres"
	case "mssql", "sqlserver":
		return "sqlserver"
	default:
		return driver
	}
}

func printStatements(name string, statements []string) {
	fmt.Printf("-- %s\n", name)
	for _, statement := range statements {
		fmt.Println(statement)
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
