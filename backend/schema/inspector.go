package schema

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"yxpg/backend/connection"
	"yxpg/backend/models"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Inspector handles database schema introspection
type Inspector struct {
	manager *connection.Manager
}

// NewInspector creates a new schema inspector
func NewInspector(manager *connection.Manager) *Inspector {
	return &Inspector{manager: manager}
}

// GetSchemas returns all schemas in the database
func (i *Inspector) GetSchemas(ctx context.Context, connID string) ([]models.SchemaInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT schema_name, schema_owner
		FROM information_schema.schemata
		WHERE schema_name NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		ORDER BY schema_name
	`

	rows, err := pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query schemas: %w", err)
	}
	defer rows.Close()

	var schemas []models.SchemaInfo
	for rows.Next() {
		var s models.SchemaInfo
		if err := rows.Scan(&s.Name, &s.Owner); err != nil {
			return nil, err
		}
		schemas = append(schemas, s)
	}

	return schemas, rows.Err()
}

// GetTables returns all tables in a schema
func (i *Inspector) GetTables(ctx context.Context, connID, schema string) ([]models.TableInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
			t.table_schema,
			t.table_name,
			CASE 
			 WHEN t.table_type = 'VIEW' THEN 'view'
			 ELSE 'table'
			END AS type,
			COALESCE(pg_catalog.obj_description(
				(c.table_schema || '.' || c.table_name)::regclass
			), '') AS comment,
			COALESCE(
				(SELECT reltuples::bigint FROM pg_class 
				 WHERE oid = (c.table_schema || '.' || c.table_name)::regclass),
				0
			) AS row_count
		FROM information_schema.tables t
		LEFT JOIN information_schema.tables c ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE t.table_schema = $1
		ORDER BY t.table_name
	`

	if schema == "" {
		schema = "public"
	}

	rows, err := pool.Query(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("failed to query tables: %w", err)
	}
	defer rows.Close()

	var tables []models.TableInfo
	for rows.Next() {
		var t models.TableInfo
		if err := rows.Scan(&t.Schema, &t.Name, &t.Type, &t.Comment, &t.RowCount); err != nil {
			return nil, err
		}
		tables = append(tables, t)
	}

	return tables, rows.Err()
}

// GetColumns returns all columns in a table
func (i *Inspector) GetColumns(ctx context.Context, connID, schema, table string) ([]models.ColumnInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
			c.table_schema,
			c.table_name,
			c.column_name,
			c.data_type,
			c.is_nullable = 'YES' AS is_nullable,
			c.column_default,
			CASE WHEN pk.column_name IS NOT NULL THEN true ELSE false END AS is_primary_key,
			c.ordinal_position,
			c.character_maximum_length,
			COALESCE(pgd.description, '') AS comment
		FROM information_schema.columns c
		LEFT JOIN (
			SELECT ku.column_name, ku.table_schema, ku.table_name
			FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage ku
				ON tc.constraint_name = ku.constraint_name
				AND tc.table_schema = ku.table_schema
			WHERE tc.constraint_type = 'PRIMARY KEY'
		) pk ON c.column_name = pk.column_name 
			AND c.table_schema = pk.table_schema 
			AND c.table_name = pk.table_name
		LEFT JOIN pg_catalog.pg_statio_all_tables st
			ON c.table_schema = st.schemaname AND c.table_name = st.relname
		LEFT JOIN pg_catalog.pg_description pgd
			ON pgd.objoid = st.relid AND pgd.objsubid = c.ordinal_position
		WHERE c.table_schema = $1 AND c.table_name = $2
		ORDER BY c.ordinal_position
	`

	rows, err := pool.Query(ctx, query, schema, table)
	if err != nil {
		return nil, fmt.Errorf("failed to query columns: %w", err)
	}
	defer rows.Close()

	var columns []models.ColumnInfo
	for rows.Next() {
		var col models.ColumnInfo
		var defaultVal interface{}
		if err := rows.Scan(
			&col.TableSchema,
			&col.TableName,
			&col.ColumnName,
			&col.DataType,
			&col.IsNullable,
			&defaultVal,
			&col.IsPrimaryKey,
			&col.OrdinalPosition,
			&col.CharacterMaximumLength,
			&col.Comment,
		); err != nil {
			return nil, err
		}
		col.DefaultValue = defaultVal
		columns = append(columns, col)
	}

	return columns, rows.Err()
}

// GetIndexes returns all indexes for a table
func (i *Inspector) GetIndexes(ctx context.Context, connID, schema, table string) ([]models.IndexInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT
			i.relname AS index_name,
			t.relname AS table_name,
			ARRAY_AGG(a.attname ORDER BY array_position(ix.indkey, a.attnum)) AS columns,
			ix.indisunique AS is_unique,
			am.amname AS index_type,
			pg_get_indexdef(ix.indexrelid) AS definition
		FROM pg_class t
		JOIN pg_index ix ON t.oid = ix.indrelid
		JOIN pg_class i ON ix.indexrelid = i.oid
		JOIN pg_am am ON i.relam = am.oid
		JOIN pg_namespace n ON t.relnamespace = n.oid
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ANY(ix.indkey)
		WHERE n.nspname = $1 AND t.relname = $2
		GROUP BY i.relname, t.relname, ix.indisunique, am.amname, ix.indexrelid
		ORDER BY i.relname
	`

	rows, err := pool.Query(ctx, query, schema, table)
	if err != nil {
		return nil, fmt.Errorf("failed to query indexes: %w", err)
	}
	defer rows.Close()

	var indexes []models.IndexInfo
	for rows.Next() {
		var idx models.IndexInfo
		if err := rows.Scan(
			&idx.IndexName,
			&idx.TableName,
			&idx.Columns,
			&idx.IsUnique,
			&idx.IndexType,
			&idx.Definition,
		); err != nil {
			return nil, err
		}
		indexes = append(indexes, idx)
	}

	return indexes, rows.Err()
}

// GetForeignKeys returns all foreign keys for a table
func (i *Inspector) GetForeignKeys(ctx context.Context, connID, schema, table string) ([]models.FKInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT
			tc.constraint_name,
			kcu.table_schema AS source_schema,
			kcu.table_name AS source_table,
			kcu.column_name AS source_column,
			ccu.table_schema AS target_schema,
			ccu.table_name AS target_table,
			ccu.column_name AS target_column,
			COALESCE(rc.update_rule, 'NO ACTION') AS on_update,
			COALESCE(rc.delete_rule, 'NO ACTION') AS on_delete
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage ccu
			ON tc.constraint_name = ccu.constraint_name
			AND tc.table_schema = ccu.table_schema
		LEFT JOIN information_schema.referential_constraints rc
			ON tc.constraint_name = rc.constraint_name
			AND tc.table_schema = rc.constraint_schema
		WHERE tc.constraint_type = 'FOREIGN KEY'
			AND tc.table_schema = $1
			AND tc.table_name = $2
		ORDER BY tc.constraint_name, kcu.ordinal_position
	`

	rows, err := pool.Query(ctx, query, schema, table)
	if err != nil {
		return nil, fmt.Errorf("failed to query foreign keys: %w", err)
	}
	defer rows.Close()

	var fks []models.FKInfo
	for rows.Next() {
		var fk models.FKInfo
		if err := rows.Scan(
			&fk.ConstraintName,
			&fk.SourceSchema,
			&fk.SourceTable,
			&fk.SourceColumn,
			&fk.TargetSchema,
			&fk.TargetTable,
			&fk.TargetColumn,
			&fk.OnUpdate,
			&fk.OnDelete,
		); err != nil {
			return nil, err
		}
		fks = append(fks, fk)
	}

	return fks, rows.Err()
}

// GetViews returns all views in a schema
func (i *Inspector) GetViews(ctx context.Context, connID, schema string) ([]models.ViewInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
			table_schema,
			table_name,
			is_insertable_into = 'NO' AS read_only,
			view_definition
		FROM information_schema.views
		WHERE table_schema = $1
		ORDER BY table_name
	`

	rows, err := pool.Query(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("failed to query views: %w", err)
	}
	defer rows.Close()

	var views []models.ViewInfo
	for rows.Next() {
		var v models.ViewInfo
		if err := rows.Scan(&v.Schema, &v.Name, &v.ReadOnly, &v.Definition); err != nil {
			return nil, err
		}
		views = append(views, v)
	}

	return views, rows.Err()
}

// GetFunctions returns all functions/procedures in a schema
func (i *Inspector) GetFunctions(ctx context.Context, connID, schema string) ([]models.FunctionInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
			n.nspname AS schema,
			p.proname AS name,
			pg_get_function_arguments(p.oid) AS arguments,
			pg_get_function_result(p.oid) AS return_type,
			l.lanname AS language
		FROM pg_proc p
		JOIN pg_namespace n ON p.pronamespace = n.oid
		JOIN pg_language l ON p.prolang = l.oid
		WHERE n.nspname = $1
		ORDER BY p.proname
	`

	rows, err := pool.Query(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("failed to query functions: %w", err)
	}
	defer rows.Close()

	var funcs []models.FunctionInfo
	for rows.Next() {
		var f models.FunctionInfo
		if err := rows.Scan(&f.Schema, &f.Name, &f.Arguments, &f.ReturnType, &f.Language); err != nil {
			return nil, err
		}
		funcs = append(funcs, f)
	}

	return funcs, rows.Err()
}

// GetFunctionDDL returns the CREATE OR REPLACE FUNCTION DDL for a function
func (i *Inspector) GetFunctionDDL(ctx context.Context, connID, schema, functionName string) (string, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return "", err
	}

	if schema == "" {
		schema = "public"
	}

	rows, err := pool.Query(ctx, `
		SELECT pg_get_functiondef(p.oid)
		FROM pg_proc p
		JOIN pg_namespace n ON p.pronamespace = n.oid
		WHERE (n.nspname = $1 OR LOWER(n.nspname) = LOWER($1))
		  AND (p.proname = $2 OR LOWER(p.proname) = LOWER($2))
		ORDER BY p.oid
	`, schema, functionName)

	if err != nil {
		return "", fmt.Errorf("failed to get function definition: %w", err)
	}
	defer rows.Close()

	var defs []string
	for rows.Next() {
		var def string
		if err := rows.Scan(&def); err == nil && strings.TrimSpace(def) != "" {
			def = strings.TrimSpace(def)
			if !strings.HasSuffix(def, ";") {
				def += ";"
			}
			defs = append(defs, def)
		}
	}

	if len(defs) == 0 {
		return "", fmt.Errorf("function '%s.%s' not found", schema, functionName)
	}

	return strings.Join(defs, "\n\n"), nil
}

// GetSequences returns all sequences in a schema
func (i *Inspector) GetSequences(ctx context.Context, connID, schema string) ([]models.SequenceInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
		 schemaname AS schema,
		 sequencename AS name,
		 data_type,
		 min_value,
		 max_value,
		 increment_by AS increment,
		 cache_size
		FROM pg_sequences
		WHERE schemaname = $1
		ORDER BY sequencename
	`

	rows, err := pool.Query(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("failed to query sequences: %w", err)
	}
	defer rows.Close()

	var seqs []models.SequenceInfo
	for rows.Next() {
		var s models.SequenceInfo
		if err := rows.Scan(
			&s.Schema,
			&s.Name,
			&s.DataType,
			&s.MinValue,
			&s.MaxValue,
			&s.Increment,
			&s.CacheSize,
		); err != nil {
			return nil, err
		}
		seqs = append(seqs, s)
	}

	return seqs, rows.Err()
}

// GetTriggers returns all triggers for a table
func (i *Inspector) GetTriggers(ctx context.Context, connID, schema, table string) ([]models.TriggerInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT
			tg.tgname AS trigger_name,
			n.nspname AS schema,
			c.relname AS table_name,
			CASE WHEN tg.tgtype & 2 = 2 THEN 'BEFORE' ELSE 'AFTER' END AS timing,
			CASE
				WHEN tg.tgtype & 4 = 4 THEN 'INSERT'
				WHEN tg.tgtype & 8 = 8 THEN 'DELETE'
				WHEN tg.tgtype & 16 = 16 THEN 'UPDATE'
				WHEN tg.tgtype & 20 = 20 THEN 'INSERT OR UPDATE'
				ELSE 'UNKNOWN'
			END AS event,
			pg_get_triggerdef(tg.oid) AS definition
		FROM pg_trigger tg
		JOIN pg_class c ON tg.tgrelid = c.oid
		JOIN pg_namespace n ON c.relnamespace = n.oid
		WHERE NOT tg.tgisinternal
			AND n.nspname = $1
			AND c.relname = $2
		ORDER BY tg.tgname
	`

	rows, err := pool.Query(ctx, query, schema, table)
	if err != nil {
		return nil, fmt.Errorf("failed to query triggers: %w", err)
	}
	defer rows.Close()

	var triggers []models.TriggerInfo
	for rows.Next() {
		var t models.TriggerInfo
		if err := rows.Scan(&t.TriggerName, &t.Schema, &t.TableName, &t.Timing, &t.Event, &t.Definition); err != nil {
			return nil, err
		}
		triggers = append(triggers, t)
	}

	return triggers, rows.Err()
}

// GetTypes returns custom types (enums, etc.) in a schema
func (i *Inspector) GetTypes(ctx context.Context, connID, schema string) ([]models.TypeInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT 
			n.nspname AS schema,
			t.typname AS name,
			CASE 
				WHEN t.typtype = 'e' THEN 'enum'
				WHEN t.typtype = 'c' THEN 'composite'
				WHEN t.typtype = 'r' THEN 'range'
				ELSE t.typtype
			END AS type,
			CASE 
				WHEN t.typtype = 'e' THEN
					ARRAY_AGG(e.enumlabel ORDER BY e.enumsortorder)
				ELSE NULL
			END AS values
		FROM pg_type t
		JOIN pg_namespace n ON t.typnamespace = n.oid
		LEFT JOIN pg_enum e ON t.oid = e.enumtypid
		WHERE n.nspname = $1
			AND t.typtype IN ('e', 'c', 'r')
		GROUP BY n.nspname, t.typname, t.typtype
		ORDER BY t.typname
	`

	rows, err := pool.Query(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("failed to query types: %w", err)
	}
	defer rows.Close()

	var types []models.TypeInfo
	for rows.Next() {
		var t models.TypeInfo
		if err := rows.Scan(&t.Schema, &t.Name, &t.Type, &t.Values); err != nil {
			return nil, err
		}
		types = append(types, t)
	}

	return types, rows.Err()
}

// GetTableDDL generates the DDL for a table, view, or materialized view
func (i *Inspector) GetTableDDL(ctx context.Context, connID, schema, table string) (string, error) {
	// Verify connection exists
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		return "", err
	}

	if schema == "" {
		schema = "public"
	}

	// 1. Check if this relation is a VIEW or MATERIALIZED VIEW via pg_class
	var relkind string
	var viewDef string
	err = pool.QueryRow(ctx, `
		SELECT c.relkind, COALESCE(pg_get_viewdef(c.oid, true), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE (n.nspname = $1 OR LOWER(n.nspname) = LOWER($1))
		  AND (c.relname = $2 OR LOWER(c.relname) = LOWER($2))
		  AND c.relkind IN ('v', 'm')
		LIMIT 1
	`, schema, table).Scan(&relkind, &viewDef)

	if err == nil && (relkind == "v" || relkind == "m") {
		viewDef = strings.TrimSpace(viewDef)
		if viewDef == "" {
			// Fallback: try information_schema.views
			_ = pool.QueryRow(ctx, `
				SELECT view_definition
				FROM information_schema.views
				WHERE (table_schema = $1 OR LOWER(table_schema) = LOWER($1))
				  AND (table_name = $2 OR LOWER(table_name) = LOWER($2))
				LIMIT 1
			`, schema, table).Scan(&viewDef)
			viewDef = strings.TrimSpace(viewDef)
		}

		if viewDef != "" {
			if strings.HasSuffix(viewDef, ";") {
				viewDef = strings.TrimSuffix(viewDef, ";")
				viewDef = strings.TrimSpace(viewDef)
			}
			viewDef = cleanViewDef(viewDef)
			if relkind == "m" {
				return fmt.Sprintf("-- View: %s.%s\n\n-- DROP MATERIALIZED VIEW %s.%s;\n\nCREATE MATERIALIZED VIEW %s.%s\n AS\n%s;", schema, table, schema, table, schema, table, viewDef), nil
			}
			return fmt.Sprintf("-- View: %s.%s\n\n-- DROP VIEW %s.%s;\n\nCREATE OR REPLACE VIEW %s.%s\n AS\n%s;", schema, table, schema, table, schema, table, viewDef), nil
		}
	}

	// 2. Secondary Fallback check: information_schema.views directly
	var isViewDef string
	errIsView := pool.QueryRow(ctx, `
		SELECT view_definition
		FROM information_schema.views
		WHERE (table_schema = $1 OR LOWER(table_schema) = LOWER($1))
		  AND (table_name = $2 OR LOWER(table_name) = LOWER($2))
		LIMIT 1
	`, schema, table).Scan(&isViewDef)

	if errIsView == nil && strings.TrimSpace(isViewDef) != "" {
		isViewDef = strings.TrimSpace(isViewDef)
		if strings.HasSuffix(isViewDef, ";") {
			isViewDef = strings.TrimSuffix(isViewDef, ";")
			isViewDef = strings.TrimSpace(isViewDef)
		}
		isViewDef = cleanViewDef(isViewDef)
		return fmt.Sprintf("-- View: %s.%s\n\n-- DROP VIEW %s.%s;\n\nCREATE OR REPLACE VIEW %s.%s\n AS\n%s;", schema, table, schema, table, schema, table, isViewDef), nil
	}

	// Get column definitions for tables
	columns, err := i.GetColumns(ctx, connID, schema, table)
	if err != nil {
		return "", err
	}

	// Get primary key
	pkCols := make([]string, 0)
	for _, col := range columns {
		if col.IsPrimaryKey {
			pkCols = append(pkCols, col.ColumnName)
		}
	}

	ddl := fmt.Sprintf("-- Table: %s.%s\n\n-- DROP TABLE %s.%s;\n\nCREATE TABLE %s.%s (\n", schema, table, schema, table, schema, table)
	for idx, col := range columns {
		ddl += fmt.Sprintf("    %s %s", col.ColumnName, formatDataType(col))
		if col.IsNullable {
			ddl += " NULL"
		} else {
			ddl += " NOT NULL"
		}
		if col.DefaultValue != nil {
			ddl += fmt.Sprintf(" DEFAULT %v", col.DefaultValue)
		}
		if idx < len(columns)-1 || len(pkCols) > 0 {
			ddl += ","
		}
		ddl += "\n"
	}

	if len(pkCols) > 0 {
		ddl += fmt.Sprintf("    CONSTRAINT %s_pkey PRIMARY KEY (%s)\n", table, joinColumns(pkCols))
	}

	ddl += ");"

	// Add indexes
	indexes, err := i.GetIndexes(ctx, connID, schema, table)
	if err == nil {
		for _, idx := range indexes {
			ddl += "\n\n" + idx.Definition + ";"
		}
	}

	return ddl, nil
}

func formatDataType(col models.ColumnInfo) string {
	dt := col.DataType
	if col.CharacterMaximumLength != nil && *col.CharacterMaximumLength > 0 {
		return fmt.Sprintf("%s(%d)", dt, *col.CharacterMaximumLength)
	}
	return dt
}

// cleanViewDef strips redundant extra parentheses from PostgreSQL view definitions
func cleanViewDef(sql string) string {
	sql = strings.TrimSpace(sql)

	// Clean (column)::type -> column::type
	reColCast := regexp.MustCompile(`\(([a-zA-Z0-9_\.]+)\)::`)
	sql = reColCast.ReplaceAllString(sql, "$1::")

	lines := strings.Split(sql, "\n")
	var cleaned []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// 1. Clean FROM ((table alias ... -> FROM table alias
		if strings.HasPrefix(trimmed, "FROM ((") {
			line = strings.Replace(line, "FROM ((", "FROM ", 1)
		} else if strings.HasPrefix(trimmed, "FROM (") {
			line = strings.Replace(line, "FROM (", "FROM ", 1)
		}

		// 2. Clean ON ((a = b))) -> ON a = b
		if strings.Contains(line, " ON ") {
			reOn := regexp.MustCompile(`ON\s+\(\((.*?)\)\)+`)
			line = reOn.ReplaceAllString(line, "ON $1")
			reOnSingle := regexp.MustCompile(`ON\s+\((.*?)\)`)
			line = reOnSingle.ReplaceAllString(line, "ON $1")
		}

		// 3. Strip extra trailing parens on JOIN lines
		if (strings.Contains(line, "JOIN ") || strings.HasPrefix(trimmed, "FROM ")) && !strings.Contains(line, "SELECT ") {
			if strings.HasSuffix(strings.TrimSpace(line), ");") {
				line = regexp.MustCompile(`\)+\s*;$`).ReplaceAllString(line, ";")
			} else if strings.HasSuffix(strings.TrimSpace(line), ")") {
				line = regexp.MustCompile(`\)+\s*$`).ReplaceAllString(line, "")
			}
		}

		// 4. Clean (((expr) || expr) -> (expr) || expr
		if strings.Contains(line, "(((") {
			line = strings.Replace(line, "(((", "(", 1)
		}

		cleaned = append(cleaned, line)
	}

	return strings.Join(cleaned, "\n")
}

func joinColumns(cols []string) string {
	result := ""
	for i, c := range cols {
		if i > 0 {
			result += ", "
		}
		result += c
	}
	return result
}

// RefreshSchema invalidates any cached schema data
func (i *Inspector) RefreshSchema(ctx context.Context, connID string) error {
	// Schema is queried fresh each time, so this is a no-op
	// but useful for future caching
	return nil
}

// GetFullSchema returns all schema objects for a connection
func (i *Inspector) GetFullSchema(ctx context.Context, connID string) (map[string]interface{}, error) {
	schemas, err := i.GetSchemas(ctx, connID)
	if err != nil {
		return nil, err
	}

	result := make(map[string]interface{})
	result["schemas"] = schemas

	for _, schema := range schemas {
		tables, err := i.GetTables(ctx, connID, schema.Name)
		if err != nil {
			continue
		}
		result[fmt.Sprintf("tables_%s", schema.Name)] = tables
	}

	return result, nil
}

// GetTableIndexSizes returns size statistics for tables and indexes in a schema (or all schemas if schema is "")
func (i *Inspector) GetTableIndexSizes(ctx context.Context, connID string, schema string) ([]models.TableIndexSizeInfo, error) {
	pool, err := i.manager.GetPool(connID)
	if err != nil {
		if connectErr := i.manager.Connect(connID); connectErr != nil {
			return nil, fmt.Errorf("connection '%s' is not active and connection attempt failed: %w", connID, connectErr)
		}
		pool, err = i.manager.GetPool(connID)
		if err != nil {
			return nil, err
		}
	}

	query := `
		SELECT
			n.nspname AS schema_name,
			c.relname AS table_name,
			COALESCE(c.reltuples::bigint, 0) AS row_count,
			pg_relation_size(c.oid) AS table_bytes,
			pg_indexes_size(c.oid) AS index_bytes,
			pg_total_relation_size(c.oid) AS total_bytes
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p')
			AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
	`

	args := []interface{}{}
	if schema != "" {
		query += " AND n.nspname = $1"
		args = append(args, schema)
	}

	query += " ORDER BY pg_total_relation_size(c.oid) DESC, c.relname ASC"

	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query table index sizes: %w", err)
	}
	defer rows.Close()

	var result []models.TableIndexSizeInfo
	for rows.Next() {
		var item models.TableIndexSizeInfo
		if err := rows.Scan(&item.Schema, &item.TableName, &item.RowCount, &item.TableBytes, &item.IndexBytes, &item.TotalBytes); err != nil {
			return nil, err
		}
		result = append(result, item)
	}

	if rows.Err() != nil {
		return nil, rows.Err()
	}

	// Fetch index breakdown for each table
	idxQuery := `
		SELECT
			n.nspname AS schema_name,
			t.relname AS table_name,
			i.relname AS index_name,
			pg_relation_size(i.oid) AS index_bytes,
			am.amname AS index_type
		FROM pg_class t
		JOIN pg_index ix ON t.oid = ix.indrelid
		JOIN pg_class i ON ix.indexrelid = i.oid
		JOIN pg_am am ON i.relam = am.oid
		JOIN pg_namespace n ON t.relnamespace = n.oid
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
	`
	idxArgs := []interface{}{}
	if schema != "" {
		idxQuery += " AND n.nspname = $1"
		idxArgs = append(idxArgs, schema)
	}
	idxQuery += " ORDER BY pg_relation_size(i.oid) DESC"

	idxRows, err := pool.Query(ctx, idxQuery, idxArgs...)
	if err == nil {
		defer idxRows.Close()
		indexMap := make(map[string][]models.IndexSizeInfo)
		for idxRows.Next() {
			var idx models.IndexSizeInfo
			if err := idxRows.Scan(&idx.Schema, &idx.TableName, &idx.IndexName, &idx.IndexBytes, &idx.IndexType); err == nil {
				key := idx.Schema + "." + idx.TableName
				indexMap[key] = append(indexMap[key], idx)
			}
		}

		for idx := range result {
			key := result[idx].Schema + "." + result[idx].TableName
			if indexes, exists := indexMap[key]; exists {
				result[idx].Indexes = indexes
			}
		}
	}

	return result, nil
}

// Helper: ensure pool exists
func ensurePool(manager *connection.Manager, connID string) (*pgxpool.Pool, error) {
	return manager.GetPool(connID)
}

