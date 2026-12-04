package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"yxpg/backend/connection"
	"yxpg/backend/dbexport"
	"yxpg/backend/ddl"
	"yxpg/backend/models"
	"yxpg/backend/query"
	"yxpg/backend/schema"
	"yxpg/backend/storage"

	"github.com/jackc/pgx/v5"
	"github.com/wailsapp/wails/v3/pkg/application"
	_ "modernc.org/sqlite"
)

// App struct
type App struct {
	ctx            context.Context
	storage        *storage.Storage
	store          *connection.Store
	manager        *connection.Manager
	inspector      *schema.Inspector
	executor       *query.Executor
	history        *query.History
	ddlExec        *ddl.Executor
	builder        *ddl.Builder
	workspaceStore *connection.WorkspaceStore
	initialQuery   string
}

// NewApp creates a new App application struct
func NewApp() *App {
	initialQuery := ""
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]

		// Handle q=...
		if strings.HasPrefix(strings.ToLower(arg), "q=") {
			initialQuery = arg[2:]
			break
		}

		// Handle -q or --query
		if (arg == "-q" || arg == "--query") && i+1 < len(args) {
			initialQuery = args[i+1]
			break
		}

		// Handle cases where the argument itself is a raw SQL query
		lowerArg := strings.ToLower(strings.TrimSpace(arg))
		if strings.HasPrefix(lowerArg, "select ") ||
			strings.HasPrefix(lowerArg, "insert ") ||
			strings.HasPrefix(lowerArg, "update ") ||
			strings.HasPrefix(lowerArg, "delete ") ||
			strings.HasPrefix(lowerArg, "with ") ||
			strings.HasPrefix(lowerArg, "create ") {
			initialQuery = arg
			break
		}
	}

	return &App{
		initialQuery: initialQuery,
	}
}

// ServiceStartup is called by Wails v3 when the app starts
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	a.startup(ctx)
	return nil
}

// ServiceShutdown is called by Wails v3 when the app stops
func (a *App) ServiceShutdown() error {
	a.shutdown(a.ctx)
	return nil
}

// startup is called when the app starts
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

	// Determine DB path
	dbPath := a.GetDbPath()

	var err error
	a.storage, err = storage.NewStorage(dbPath)
	if err != nil {
		fmt.Printf("[Startup] Failed to initialize SQLite storage at %s: %v\n", dbPath, err)
		return
	}
	_ = a.saveConfigValue("db_path", a.storage.Path())

	// Initialize store
	a.store, err = connection.NewStore(a.storage.DB())
	if err != nil {
		fmt.Printf("[Startup] Failed to create connection store: %v\n", err)
		return
	}

	// Initialize connection manager
	a.manager = connection.NewManager(a.store)

	// Initialize schema inspector
	a.inspector = schema.NewInspector(a.manager)

	// Initialize query history
	a.history, err = query.NewHistory(a.storage.DB())
	if err != nil {
		fmt.Printf("[Startup] Warning: Query history disabled: %v\n", err)
		a.history = nil
	}

	// Initialize query executor
	a.executor = query.NewExecutor(a.manager, a.history)

	// Initialize DDL executor
	a.ddlExec = ddl.NewExecutor(a.manager)
	a.builder = ddl.NewBuilder()

	// Initialize workspace store
	a.workspaceStore, err = connection.NewWorkspaceStore(a.storage.DB())
	if err != nil {
		fmt.Printf("[Startup] Failed to create workspace store: %v\n", err)
	}

	// Sync and connect on startup in background
	go func() {
		time.Sleep(500 * time.Millisecond)
		_, err := a.SyncServerConnections()
		if err != nil {
			fmt.Printf("[Startup] SyncServerConnections failed: %v. Connecting saved local connections.\n", err)
		}
		a.manager.ConnectAll()
	}()
}

// GetInitialQuery returns the query passed via command line, if any
func (a *App) GetInitialQuery() string {
	return a.initialQuery
}

// shutdown is called when the app stops
func (a *App) shutdown(ctx context.Context) {
	if a.manager != nil {
		a.manager.Cleanup()
	}
	if a.history != nil {
		a.history.Close()
	}
	if a.storage != nil {
		a.storage.Close()
	}
}

// ==================== CONNECTION METHODS ====================

// AddConnection saves a new connection
func (a *App) AddConnection(conn models.Connection) error {
	return a.manager.AddConnection(conn)
}

// UpdateConnection updates an existing connection
func (a *App) UpdateConnection(conn models.Connection) error {
	return a.manager.UpdateConnection(conn)
}

// TestConnection tests if a connection can be established
func (a *App) TestConnection(conn models.Connection) (models.ConnectionTestResult, error) {
	result, err := a.manager.TestConnection(conn)
	return result, err
}

// ListConnections returns all saved connections
func (a *App) ListConnections() []models.Connection {
	return a.manager.ListConnections()
}

// DeleteConnection removes a connection
func (a *App) DeleteConnection(id string) error {
	return a.manager.DeleteConnection(id)
}

// Connect opens a connection pool
func (a *App) Connect(id string) error {
	return a.manager.Connect(id)
}

// Disconnect closes a connection pool
func (a *App) Disconnect(id string) error {
	return a.manager.Disconnect(id)
}

// GetActiveConnections returns IDs of active connections
func (a *App) GetActiveConnections() []string {
	return a.manager.GetActiveConnections()
}

// ==================== SCHEMA METHODS ====================

// GetSchemas returns all schemas
func (a *App) GetSchemas(connID string) ([]models.SchemaInfo, error) {
	return a.inspector.GetSchemas(a.ctx, connID)
}

// GetTables returns tables in a schema
func (a *App) GetTables(connID, schemaName string) ([]models.TableInfo, error) {
	return a.inspector.GetTables(a.ctx, connID, schemaName)
}

// GetColumns returns columns for a table
func (a *App) GetColumns(connID, schemaName, table string) ([]models.ColumnInfo, error) {
	return a.inspector.GetColumns(a.ctx, connID, schemaName, table)
}

// GetIndexes returns indexes for a table
func (a *App) GetIndexes(connID, schemaName, table string) ([]models.IndexInfo, error) {
	return a.inspector.GetIndexes(a.ctx, connID, schemaName, table)
}

// GetForeignKeys returns foreign keys for a table
func (a *App) GetForeignKeys(connID, schemaName, table string) ([]models.FKInfo, error) {
	return a.inspector.GetForeignKeys(a.ctx, connID, schemaName, table)
}

// GetViews returns views in a schema
func (a *App) GetViews(connID, schemaName string) ([]models.ViewInfo, error) {
	return a.inspector.GetViews(a.ctx, connID, schemaName)
}

// GetFunctions returns functions in a schema
func (a *App) GetFunctions(connID, schemaName string) ([]models.FunctionInfo, error) {
	return a.inspector.GetFunctions(a.ctx, connID, schemaName)
}

// GetSequences returns sequences in a schema
func (a *App) GetSequences(connID, schemaName string) ([]models.SequenceInfo, error) {
	return a.inspector.GetSequences(a.ctx, connID, schemaName)
}

// GetTriggers returns triggers for a table
func (a *App) GetTriggers(connID, schemaName, table string) ([]models.TriggerInfo, error) {
	return a.inspector.GetTriggers(a.ctx, connID, schemaName, table)
}

// GetTypes returns custom types in a schema
func (a *App) GetTypes(connID, schemaName string) ([]models.TypeInfo, error) {
	return a.inspector.GetTypes(a.ctx, connID, schemaName)
}

// GetTableDDL returns DDL for a table
func (a *App) GetTableDDL(connID, schemaName, table string) (string, error) {
	return a.inspector.GetTableDDL(a.ctx, connID, schemaName, table)
}

// GetFunctionDDL returns DDL for a function
func (a *App) GetFunctionDDL(connID, schemaName, functionName string) (string, error) {
	return a.inspector.GetFunctionDDL(a.ctx, connID, schemaName, functionName)
}

// RefreshSchema refreshes schema cache
func (a *App) RefreshSchema(connID string) error {
	return a.inspector.RefreshSchema(a.ctx, connID)
}

// GetFullSchema returns all schema objects
func (a *App) GetFullSchema(connID string) (map[string]interface{}, error) {
	return a.inspector.GetFullSchema(a.ctx, connID)
}

// GetTableIndexSizes returns table and index size statistics
func (a *App) GetTableIndexSizes(connID, schemaName string) ([]models.TableIndexSizeInfo, error) {
	return a.inspector.GetTableIndexSizes(a.ctx, connID, schemaName)
}


// ==================== QUERY METHODS ====================

// ExecuteQuery executes a SQL query
func (a *App) ExecuteQuery(connID, sql string, timeout int) models.QueryResult {
	return a.executor.Execute(a.ctx, connID, sql, timeout)
}

// ExecuteMultipleQueries splits and executes multiple SQL statements
func (a *App) ExecuteMultipleQueries(connID, sql string, timeout int) []models.QueryResult {
	return a.executor.ExecuteMultiple(a.ctx, connID, sql, timeout)
}

// ExecuteQueryPaged executes a SQL query with server-side pagination (LIMIT/OFFSET)
func (a *App) ExecuteQueryPaged(connID, sql string, page, pageSize, timeout int) models.QueryResult {
	return a.executor.ExecutePaged(a.ctx, connID, sql, page, pageSize, timeout)
}

// CancelQuery cancels an active query
func (a *App) CancelQuery(connID string) error {
	return a.executor.CancelQuery(connID)
}

// ExplainQuery runs EXPLAIN ANALYZE
func (a *App) ExplainQuery(connID, sql string) models.ExplainResult {
	return a.executor.ExplainQuery(a.ctx, connID, sql)
}

// GetQueryHistory returns query history
func (a *App) GetQueryHistory(connID string, limit int) ([]models.QueryHistoryEntry, error) {
	return a.executor.GetHistory(connID, limit)
}

// SaveQuery saves a named query
func (a *App) SaveQuery(name, sql string) error {
	return a.executor.SaveQuery(name, sql)
}

// GetSavedQueries returns all saved queries
func (a *App) GetSavedQueries() ([]models.SavedQuery, error) {
	return a.executor.GetSavedQueries()
}

// BrowseTable retrieves paginated data from a table
func (a *App) BrowseTable(connID, schemaName, table string, opts models.BrowseOptions) models.QueryResult {
	return query.BrowseTable(a.ctx, a.manager, connID, schemaName, table, opts)
}

// ==================== DDL METHODS ====================

// CreateTable creates a new table
func (a *App) CreateTable(connID string, def models.TableDefinition) (string, error) {
	return a.ddlExec.CreateTable(a.ctx, connID, def)
}

// AlterTable alters an existing table
func (a *App) AlterTable(connID string, original, modified models.TableDefinition) ([]string, error) {
	return a.ddlExec.AlterTable(a.ctx, connID, original, modified)
}

// DropTable drops a table
func (a *App) DropTable(connID, schemaName, table string, cascade bool) error {
	return a.ddlExec.DropTable(a.ctx, connID, schemaName, table, cascade)
}

// RenameTable renames a table
func (a *App) RenameTable(connID, schemaName, oldName, newName string) error {
	return a.ddlExec.RenameTable(a.ctx, connID, schemaName, oldName, newName)
}

// CreateIndex creates a new index
func (a *App) CreateIndex(connID string, def models.IndexDefinition) error {
	return a.ddlExec.CreateIndex(a.ctx, connID, def)
}

// DropIndex drops an index
func (a *App) DropIndex(connID, indexName string) error {
	return a.ddlExec.DropIndex(a.ctx, connID, indexName)
}

// AddForeignKey adds a foreign key
func (a *App) AddForeignKey(connID string, def models.FKDefinition) error {
	return a.ddlExec.AddForeignKey(a.ctx, connID, def)
}

// DropConstraint drops a constraint
func (a *App) DropConstraint(connID, schemaName, table, constraint string) error {
	return a.ddlExec.DropConstraint(a.ctx, connID, schemaName, table, constraint)
}

// ExecuteRawDDL executes a raw DDL statement
func (a *App) ExecuteRawDDL(connID, sql string) error {
	return a.ddlExec.ExecuteRaw(a.ctx, connID, sql)
}

// ==================== EXPORT METHODS ====================

// ExportData exports query result data
func (a *App) ExportData(result models.QueryResult, format string, schemaName, table string) (string, error) {
	switch format {
	case "csv":
		return dbexport.ExportCSV(result, ",")
	case "json":
		return dbexport.ExportJSON(result)
	case "sql":
		return dbexport.ExportSQL(result, schemaName, table)
	default:
		return "", fmt.Errorf("unsupported format: %s", format)
	}
}

// GetDatabases returns all databases for a connection
func (a *App) GetDatabases(connID string) ([]string, error) {
	pool, err := a.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := pool.Query(ctx, "SELECT datname FROM pg_database WHERE datistemplate = false ORDER BY datname")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var dbs []string
	for rows.Next() {
		var db string
		if err := rows.Scan(&db); err == nil {
			dbs = append(dbs, db)
		}
	}
	return dbs, nil
}

// BrowseBackupFile opens save dialog and returns the file path
func (a *App) BrowseBackupFile(defaultFilename string) (string, error) {
	return application.Get().Dialog.SaveFileWithOptions(&application.SaveFileDialogOptions{
		Filename: defaultFilename,
		Title:    "Choose Backup Save Location",
		Filters: []application.FileFilter{
			{DisplayName: "SQL Files (*.sql)", Pattern: "*.sql"},
			{DisplayName: "Backup Files (*.backup; *.dump)", Pattern: "*.backup;*.dump"},
			{DisplayName: "All Files (*.*)", Pattern: "*.*"},
		},
	}).PromptForSingleSelection()
}

// BrowseBackupFolder opens folder selection dialog and returns the path
func (a *App) BrowseBackupFolder() (string, error) {
	return application.Get().Dialog.OpenFileWithOptions(&application.OpenFileDialogOptions{
		Title:                "Choose Backup Directory",
		CanChooseDirectories: true,
		CanChooseFiles:       false,
	}).PromptForSingleSelection()
}

// StartBackup begins the pg_dump process
func (a *App) StartBackup(opts dbexport.BackupOptions) error {
	conn, err := a.manager.GetConn(opts.ConnectionID)
	if err != nil {
		return fmt.Errorf("failed to retrieve connection: %w", err)
	}
	if conn == nil {
		return fmt.Errorf("connection not found: %s", opts.ConnectionID)
	}

	// Fallback to config path if not provided by frontend
	if opts.PgBinPath == "" {
		config := a.loadConfigMap()
		opts.PgBinPath = config["pg_bin_path"]
	}

	return dbexport.RunPgDump(a.ctx, *conn, opts)
}

// StartMaintenance begins the database maintenance process
func (a *App) StartMaintenance(opts dbexport.MaintenanceOptions) error {
	conn, err := a.manager.GetConn(opts.ConnectionID)
	if err != nil {
		return fmt.Errorf("failed to retrieve connection: %w", err)
	}
	if conn == nil {
		return fmt.Errorf("connection not found: %s", opts.ConnectionID)
	}

	return dbexport.RunMaintenance(a.ctx, *conn, opts)
}


// OpenFolder opens the folder containing the specified path in the OS file explorer
func (a *App) OpenFolder(path string) error {
	fi, err := os.Stat(path)
	var dir string
	if err == nil && fi.IsDir() {
		dir = path
	} else {
		dir = filepath.Dir(path)
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", filepath.Clean(dir))
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	return cmd.Start()
}

// GetPgBinPath reads pg_bin_path from configuration file yxpg.conf
func (a *App) GetPgBinPath() string {
	config := a.loadConfigMap()
	return config["pg_bin_path"]
}

// SavePgBinPath updates pg_bin_path in configuration file yxpg.conf
func (a *App) SavePgBinPath(path string) error {
	return a.saveConfigValue("pg_bin_path", path)
}

// GetDbPath reads the active SQLite database path from memory or yxpg.conf
func (a *App) GetDbPath() string {
	if a.storage != nil && a.storage.Path() != "" {
		return a.storage.Path()
	}
	config := a.loadConfigMap()
	if path, ok := config["db_path"]; ok && strings.TrimSpace(path) != "" {
		return path
	}
	return storage.GetDefaultDbPath()
}

// SelectDbFile opens a file dialog to pick/create SQLite database file (.sys)
func (a *App) SelectDbFile() (string, error) {
	return application.Get().Dialog.OpenFileWithOptions(&application.OpenFileDialogOptions{
		Title:          "Pilih / Buat File Database SQLite (.sys)",
		CanChooseFiles: true,
		Filters: []application.FileFilter{
			{
				DisplayName: "SQLite Database (*.sys;*.db;*.sqlite)",
				Pattern:     "*.sys;*.db;*.sqlite",
			},
			{
				DisplayName: "Semua File (*.*)",
				Pattern:     "*.*",
			},
		},
	}).PromptForSingleSelection()
}

// SetDbPath sets the active SQLite database path, re-opens the DB, and reloads data stores
func (a *App) SetDbPath(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("path database tidak boleh kosong")
	}

	if a.storage == nil {
		var err error
		a.storage, err = storage.NewStorage(path)
		if err != nil {
			return err
		}
	} else {
		if err := a.storage.Open(path); err != nil {
			return err
		}
	}

	_ = a.saveConfigValue("db_path", a.storage.Path())

	db := a.storage.DB()
	if a.store != nil {
		if err := a.store.SetDB(db); err != nil {
			return fmt.Errorf("failed to update connection store: %w", err)
		}
	}
	if a.history != nil {
		if err := a.history.SetDB(db); err != nil {
			fmt.Printf("Warning: failed to update history store: %v\n", err)
		}
	}
	if a.workspaceStore != nil {
		if err := a.workspaceStore.SetDB(db); err != nil {
			fmt.Printf("Warning: failed to update workspace store: %v\n", err)
		}
	}

	return nil
}

// RefreshDb re-reads and re-opens the current SQLite database and data stores
func (a *App) RefreshDb() error {
	currentPath := a.GetDbPath()
	return a.SetDbPath(currentPath)
}

// saveConfigValue writes or updates a configuration key in yxpg.conf
func (a *App) saveConfigValue(key, value string) error {
	filename := "yxpg.conf"
	
	// Locate config path using the same search order
	var paths []string
	if cwd, err := os.Getwd(); err == nil {
		paths = append(paths, filepath.Join(cwd, filename))
	}
	if exePath, err := os.Executable(); err == nil {
		paths = append(paths, filepath.Join(filepath.Dir(exePath), filename))
	}
	if homeDir, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(homeDir, ".yxpg", filename))
	}

	var activePath string
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			activePath = p
			break
		}
	}

	// If none found, write to user home ~/.yxpg/yxpg.conf
	if activePath == "" {
		if homeDir, err := os.UserHomeDir(); err == nil {
			configDir := filepath.Join(homeDir, ".yxpg")
			_ = os.MkdirAll(configDir, 0755)
			activePath = filepath.Join(configDir, filename)
		}
	}

	if activePath == "" {
		return fmt.Errorf("unable to determine configuration file path")
	}

	// Read existing file lines
	var lines []string
	found := false

	if file, err := os.Open(activePath); err == nil {
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			line := scanner.Text()
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") && strings.Contains(trimmed, "=") {
				parts := strings.SplitN(trimmed, "=", 2)
				if strings.TrimSpace(parts[0]) == key {
					// Update line
					line = fmt.Sprintf("%s=%s", key, value)
					found = true
				}
			}
			lines = append(lines, line)
		}
		if err := scanner.Err(); err != nil {
			file.Close()
			return fmt.Errorf("failed to scan configuration file: %w", err)
		}
		file.Close()
	}

	// If key was not found in the file, append it
	if !found {
		lines = append(lines, fmt.Sprintf("%s=%s", key, value))
	}

	// Write back to file
	content := strings.Join(lines, "\n")
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	return os.WriteFile(activePath, []byte(content), 0644)
}

// ==================== UTILITY METHODS ====================

// GetConnInfo returns connection info for display
func (a *App) GetConnInfo(connID string) (host, user, db string, ok bool) {
	return a.manager.GetConnInfo(connID)
}

// GetDatabaseName returns database name for a connection
func (a *App) GetDatabaseName(connID string) string {
	return a.manager.GetDatabaseName(connID)
}

// IsConnected checks if a connection is active
func (a *App) IsConnected(connID string) bool {
	return a.manager.IsConnected(connID)
}

// GetTimestamp returns current timestamp
func (a *App) GetTimestamp() string {
	return time.Now().Format("15:04:05")
}

// loadConfigMap searches for and loads configuration from yxpg.conf.
// It checks current working directory, executable directory, and home directory config folder.
// If none exists, it writes a default one to the home folder.
func (a *App) loadConfigMap() map[string]string {
	filename := "yxpg.conf"
	config := make(map[string]string)

	// Paths to check
	var paths []string

	// 1. Current working directory
	if cwd, err := os.Getwd(); err == nil {
		paths = append(paths, filepath.Join(cwd, filename))
	}

	// 2. Executable directory
	if exePath, err := os.Executable(); err == nil {
		paths = append(paths, filepath.Join(filepath.Dir(exePath), filename))
	}

	// 3. User home directory ~/.yxpg/yxpg.conf
	if homeDir, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(homeDir, ".yxpg", filename))
	}

	var foundPath string
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			foundPath = p
			break
		}
	}

	// If not found, create default config in user home ~/.yxpg/yxpg.conf
	if foundPath == "" {
		if homeDir, err := os.UserHomeDir(); err == nil {
			configDir := filepath.Join(homeDir, ".yxpg")
			_ = os.MkdirAll(configDir, 0755)
			defaultPath := filepath.Join(configDir, filename)
			
			content := `# YxPg Configuration File

# ==========================================
# Central Database Connection Settings
# Configure connection to the central database
# ==========================================
host=localhost
port=5432
user=postgres
password=
dbname=postgres
sslmode=disable

# ==========================================
# Default Settings for New Connections
# Configure default parameters for the New Connection dialog
# ==========================================
default_host=localhost
default_port=5432
default_username=postgres
default_password=
default_database=postgres
`
			if err := os.WriteFile(defaultPath, []byte(content), 0644); err == nil {
				foundPath = defaultPath
				fmt.Printf("[Config] Created default config file at: %s\n", defaultPath)
			}
		}
	}

	if foundPath == "" {
		return config
	}

	file, err := os.Open(foundPath)
	if err != nil {
		return config
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skip empty lines or comments
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		config[key] = val
	}

	if err := scanner.Err(); err != nil {
		fmt.Printf("[Config] Error scanning config file: %v\n", err)
	}

	return config
}

// loadDSNFromConfig loads the DSN connection string from yxpg.conf.
func (a *App) loadDSNFromConfig() string {
	defaultDSN := "host=localhost port=5432 user=postgres password= dbname=postgres sslmode=disable"
	config := a.loadConfigMap()

	if len(config) == 0 {
		return defaultDSN
	}

	// If user defined a full DSN key, use it
	if dsnVal, ok := config["dsn"]; ok && dsnVal != "" {
		return dsnVal
	}

	// Build connection string from individual params if available
	host := config["host"]
	port := config["port"]
	user := config["user"]
	password := config["password"]
	dbname := config["dbname"]
	sslmode := config["sslmode"]

	// Fallback to defaults for missing fields
	if host == "" { host = "localhost" }
	if port == "" { port = "5432" }
	if user == "" { user = "postgres" }
	if password == "" { password = "" }
	if dbname == "" { dbname = "postgres" }
	if sslmode == "" { sslmode = "disable" }

	return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=%s", 
		host, port, user, password, dbname, sslmode)
}

// DefaultConnectionConfig represents the default parameters for a new connection
type DefaultConnectionConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Database string `json:"database"`
}

// GetDefaultConnectionConfig returns the configured default settings for new connections from yxpg.conf
func (a *App) GetDefaultConnectionConfig() DefaultConnectionConfig {
	config := a.loadConfigMap()
	
	// Parse port
	port := 5432
	if portStr, ok := config["default_port"]; ok && portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
	}
	
	dHost := "localhost"
	if h, ok := config["default_host"]; ok && h != "" {
		dHost = h
	}
	
	dUser := "postgres"
	if u, ok := config["default_username"]; ok && u != "" {
		dUser = u
	}
	
	dPass := ""
	if p, ok := config["default_password"]; ok {
		dPass = p
	}
	
	dDB := "postgres"
	if d, ok := config["default_database"]; ok && d != "" {
		dDB = d
	}
	
	return DefaultConnectionConfig{
		Host:     dHost,
		Port:     port,
		Username: dUser,
		Password: dPass,
		Database: dDB,
	}
}

// SyncServerConnections connects to the yxz database and fetches servers from public._server table
func (a *App) SyncServerConnections() (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dsn := a.loadDSNFromConfig()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, fmt.Errorf("failed to connect to yxz db: %w", err)
	}
	defer conn.Close(ctx)

	rows, err := conn.Query(ctx, `
		SELECT
			pkserver,
			server_key,
			host,
			port,
			username,
			password,
			db_name,
			is_active,
			created_at,
			_default
		FROM
			public._server
	`)
	if err != nil {
		return 0, fmt.Errorf("failed to query _server table: %w", err)
	}
	defer rows.Close()

	var syncedCount int
	existingConns := a.manager.ListConnections()
	existingMap := make(map[string]models.Connection)
	for _, c := range existingConns {
		existingMap[c.ID] = c
	}

	for rows.Next() {
		var pkserver interface{}
		var serverKey string
		var host string
		var port int
		var username string
		var password string
		var dbName string
		var isActive bool
		var createdAt time.Time
		var isDefault interface{}

		err := rows.Scan(
			&pkserver,
			&serverKey,
			&host,
			&port,
			&username,
			&password,
			&dbName,
			&isActive,
			&createdAt,
			&isDefault,
		)
		if err != nil {
			return syncedCount, fmt.Errorf("failed to scan row: %w", err)
		}

		if !isActive {
			continue
		}

		connID := serverKey
		if connID == "" {
			connID = fmt.Sprintf("%v", pkserver)
		}

		newConn := models.Connection{
			ID:        connID,
			Name:      serverKey,
			Host:      host,
			Port:      port,
			Database:  dbName,
			Username:  username,
			Password:  password,
			SSLMode:   "disable",
			Color:     getRandomColor(),
			CreatedAt: createdAt,
		}

		// Save to store
		if _, exists := existingMap[connID]; exists {
			err = a.manager.UpdateConnection(newConn)
		} else {
			err = a.manager.AddConnection(newConn)
		}

		if err != nil {
			return syncedCount, fmt.Errorf("failed to save connection %s: %w", serverKey, err)
		}
		syncedCount++
	}

	// Connect all databases concurrently
	a.manager.ConnectAll()

	return syncedCount, nil
}

// SyncPgAdminConnections imports server configs from pgAdmin 4 (pgadmin4.db SQLite database)
func (a *App) SyncPgAdminConnections() (int, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return 0, fmt.Errorf("APPDATA environment variable not set")
	}
	dbPath := filepath.Join(appData, "pgAdmin", "pgadmin4.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return 0, fmt.Errorf("pgAdmin 4 database not found at: %s", dbPath)
	}

	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open pgadmin database: %w", err)
	}
	defer db.Close()

	// Query the server table from pgAdmin 4 SQLite db
	rows, err := db.Query("SELECT name, host, port, maintenance_db, username FROM server")
	if err != nil {
		return 0, fmt.Errorf("failed to query servers from pgadmin database: %w", err)
	}
	defer rows.Close()

	var syncedCount int
	existingConns := a.manager.ListConnections()
	existingMap := make(map[string]models.Connection)
	for _, c := range existingConns {
		existingMap[c.ID] = c
	}

	for rows.Next() {
		var name sql.NullString
		var host sql.NullString
		var port sql.NullInt64
		var dbName sql.NullString
		var username sql.NullString

		err := rows.Scan(&name, &host, &port, &dbName, &username)
		if err != nil {
			continue // Skip unreadable rows
		}

		if !host.Valid || host.String == "" {
			continue
		}

		p := 5432
		if port.Valid {
			p = int(port.Int64)
		}

		dName := "postgres"
		if dbName.Valid && dbName.String != "" {
			dName = dbName.String
		}

		uName := "postgres"
		if username.Valid && username.String != "" {
			uName = username.String
		}

		connName := name.String
		if connName == "" {
			connName = host.String
		}

		// Generate a unique ID for this connection
		connID := fmt.Sprintf("pgadmin_%s_%s_%d_%s", connName, host.String, p, dName)

		newConn := models.Connection{
			ID:        connID,
			Name:      connName,
			Host:      host.String,
			Port:      p,
			Database:  dName,
			Username:  uName,
			Password:  "",
			SSLMode:   "disable",
			Color:     getRandomColor(),
			CreatedAt: time.Now(),
		}

		// If a connection with this ID or endpoints already exists, skip it
		exists := false
		for _, c := range existingMap {
			if c.ID == connID || (c.Host == newConn.Host && c.Port == newConn.Port && c.Database == newConn.Database && c.Username == newConn.Username) {
				exists = true
				break
			}
		}

		if !exists {
			err = a.manager.AddConnection(newConn)
			if err == nil {
				syncedCount++
			}
		}
	}

	return syncedCount, nil
}

// CatalogItem represents a searchable database object
type CatalogItem struct {
	ConnectionID   string `json:"connection_id"`
	ConnectionName string `json:"connection_name"`
	DatabaseName   string `json:"database_name"`
	Schema         string `json:"schema"`
	Name           string `json:"name"`
	Type           string `json:"type"` // "table", "view", "function"
}

// GetSearchCatalog returns all tables, views, and functions for all active connections
func (a *App) GetSearchCatalog() ([]CatalogItem, error) {
	activeIDs := a.manager.GetActiveConnections()
	fmt.Printf("[GetSearchCatalog] activeIDs: %v\n", activeIDs)
	var result []CatalogItem

	for _, connID := range activeIDs {
		pool, err := a.manager.GetPool(connID)
		if err != nil {
			fmt.Printf("[GetSearchCatalog] GetPool error for %s: %v\n", connID, err)
			continue
		}

		_, _, dbName, ok := a.manager.GetConnInfo(connID)
		if !ok {
			fmt.Printf("[GetSearchCatalog] GetConnInfo failed for %s\n", connID)
			continue
		}

		connConfig, err := a.manager.GetConn(connID)
		connName := connID
		if err == nil && connConfig != nil {
			connName = connConfig.Name
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

		query := `
			SELECT table_schema AS schema_name, table_name AS item_name, CASE WHEN table_type = 'VIEW' THEN 'view' ELSE 'table' END AS item_type
			FROM information_schema.tables
			WHERE table_schema NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
			UNION ALL
			SELECT n.nspname AS schema_name, p.proname AS item_name, CASE WHEN t.typname = 'trigger' THEN 'trigger' ELSE 'function' END AS item_type
			FROM pg_proc p
			JOIN pg_namespace n ON p.pronamespace = n.oid
			LEFT JOIN pg_type t ON p.prorettype = t.oid
			WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
			ORDER BY schema_name, item_name;
		`

		rows, err := pool.Query(ctx, query)
		if err != nil {
			fmt.Printf("[GetSearchCatalog] Query error for %s: %v\n", connID, err)
			cancel()
			continue
		}

		count := 0
		for rows.Next() {
			var item CatalogItem
			item.ConnectionID = connID
			item.ConnectionName = connName
			item.DatabaseName = dbName
			if err := rows.Scan(&item.Schema, &item.Name, &item.Type); err == nil {
				result = append(result, item)
				count++
			} else {
				fmt.Printf("[GetSearchCatalog] Scan error: %v\n", err)
			}
		}
		rows.Close()
		cancel()
		fmt.Printf("[GetSearchCatalog] Found %d items for connection %s (%s)\n", count, connID, connName)
	}

	if result == nil {
		result = []CatalogItem{}
	}

	fmt.Printf("[GetSearchCatalog] Total items: %d\n", len(result))
	return result, nil
}

// LoadWorkspace returns the saved workspace tree JSON
func (a *App) LoadWorkspace() (string, error) {
	if a.workspaceStore == nil {
		return "[]", fmt.Errorf("workspace store not initialized")
	}
	err := a.workspaceStore.Load()
	return a.workspaceStore.Data, err
}

// SaveWorkspace saves the workspace tree JSON
func (a *App) SaveWorkspace(data string) error {
	if a.workspaceStore == nil {
		return fmt.Errorf("workspace store not initialized")
	}
	return a.workspaceStore.Save(data)
}

func getRandomColor() string {
	colors := []string{
		"#00C9A7", // Teal
		"#3B82F6", // Blue
		"#F59E0B", // Amber
		"#EF4444", // Red
		"#10B981", // Green
		"#8B5CF6", // Purple
		"#EC4899", // Pink
		"#06B6D4", // Cyan
	}
	index := time.Now().UnixNano() % int64(len(colors))
	return colors[index]
}


