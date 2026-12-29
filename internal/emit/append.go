package emit

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/FavioJasso/kempt/internal/infer"
	"github.com/FavioJasso/kempt/internal/normalize"
	"github.com/FavioJasso/kempt/internal/plan"
)

// existingColumn is a column of a table kempt appends to.
type existingColumn struct {
	dataType         string
	precision, scale sql.NullInt64
	affinity         string // SQLite only
}

// checkAppend refuses --if-exists append when the existing table cannot hold
// the new values without changing them: a missing column, decimals going
// into an integer column or a NUMERIC with fewer digits (both round
// silently), timestamps going into a DATE column (drops the time), or text
// going into a column that is not text ("02134" becomes 2134).
func checkAppend(cols map[string]existingColumn, p *plan.Plan, name string) error {
	for j, c := range p.Columns {
		ec, ok := cols[strings.ToLower(c.Name)]
		if !ok {
			return fmt.Errorf("emit: append to %s: the table has no column %s; load into a new table or use --if-exists replace", name, c.Name)
		}
		dt := strings.ToLower(ec.dataType)
		bad := false
		switch c.Type.Base {
		case infer.Decimal:
			switch {
			case strings.Contains(dt, "int") || dt == "boolean" || dt == "bit":
				bad = true
			case dt == "numeric" || dt == "decimal":
				if ec.precision.Valid && ec.scale.Valid {
					bad = int(ec.scale.Int64) < c.Type.Scale || int(ec.precision.Int64-ec.scale.Int64) < c.Type.Precision-c.Type.Scale
				}
			}
		case infer.Int, infer.BigInt:
			if (dt == "numeric" || dt == "decimal") && ec.precision.Valid && ec.scale.Valid {
				bad = int(ec.precision.Int64-ec.scale.Int64) < 19 && c.Type.Base == infer.BigInt
			}
		case infer.Timestamp:
			bad = dt == "date"
		case infer.Text:
			// A column with no values is typed as text; its NULLs fit anywhere.
			bad = convertsText(dt) && hasValue(p.Rows, j)
			if ec.affinity == affNumeric && dt != "numeric" && dt != "decimal" && dt != "boolean" {
				// SQLite keeps "TBD" in a DATE or UUID column as it is and
				// converts only text that looks like a number (below).
				bad = false
			}
		}
		if ec.affinity != "" && !bad {
			for _, row := range p.Rows {
				if sqliteChanges(ec.affinity, cell(row, j)) {
					bad = true
					break
				}
			}
		}
		if bad {
			return fmt.Errorf("emit: append to %s: column %s is %s but the new values need %s and would be changed; load into a new table or use --if-exists replace",
				name, c.Name, describeColumn(ec), c.Type)
		}
	}
	return nil
}

// convertsText reports whether a column of type dt (lower case) parses text
// into something else, such as a number or a date, instead of storing it.
func convertsText(dt string) bool {
	switch dt {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint",
		"numeric", "decimal", "real", "float", "double", "double precision", "money",
		"boolean", "bit", "date", "datetime", "year", "interval":
		return true
	}
	return strings.HasPrefix(dt, "time") // time, timestamp, with or without time zone
}

// hasValue reports whether any row has a non-NULL value in column j.
func hasValue(rows [][]any, j int) bool {
	for _, row := range rows {
		if cell(row, j) != nil {
			return true
		}
	}
	return false
}

func describeColumn(ec existingColumn) string {
	if ec.precision.Valid && ec.scale.Valid && (ec.dataType == "numeric" || ec.dataType == "decimal") {
		return fmt.Sprintf("%s(%d,%d)", ec.dataType, ec.precision.Int64, ec.scale.Int64)
	}
	return ec.dataType
}

// pgColumns reads an existing Postgres table's columns.
func pgColumns(ctx context.Context, tx pgx.Tx, schema, table string) (map[string]existingColumn, error) {
	rows, err := tx.Query(ctx, `SELECT column_name, data_type, numeric_precision, numeric_scale
		FROM information_schema.columns
		WHERE table_schema = coalesce(nullif($1, ''), current_schema()) AND table_name = $2`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]existingColumn{}
	for rows.Next() {
		var name string
		var ec existingColumn
		var p, s *int64
		if err := rows.Scan(&name, &ec.dataType, &p, &s); err != nil {
			return nil, err
		}
		if p != nil {
			ec.precision = sql.NullInt64{Int64: *p, Valid: true}
		}
		if s != nil {
			ec.scale = sql.NullInt64{Int64: *s, Valid: true}
		}
		out[strings.ToLower(name)] = ec
	}
	return out, rows.Err()
}

// mysqlColumns reads an existing MySQL table's columns.
func mysqlColumns(ctx context.Context, q sqlDB, schema, table string) (map[string]existingColumn, error) {
	rows, err := q.QueryContext(ctx, `SELECT column_name, data_type, numeric_precision, numeric_scale
		FROM information_schema.columns
		WHERE table_schema = coalesce(nullif(?, ''), DATABASE()) AND table_name = ?`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]existingColumn{}
	for rows.Next() {
		var name string
		var ec existingColumn
		if err := rows.Scan(&name, &ec.dataType, &ec.precision, &ec.scale); err != nil {
			return nil, err
		}
		out[strings.ToLower(name)] = ec
	}
	return out, rows.Err()
}

// sqliteColumns reads an existing SQLite table's columns.
func sqliteColumns(ctx context.Context, q sqlDB, schema, table string) (map[string]existingColumn, error) {
	if schema == "" {
		schema = "main"
	}
	rows, err := q.QueryContext(ctx, `SELECT name, type, EXISTS (SELECT 1 FROM pragma_table_list
			WHERE schema = ?2 COLLATE NOCASE AND name = ?1 COLLATE NOCASE AND strict)
		FROM pragma_table_info(?1, ?2)`, table, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]existingColumn{}
	for rows.Next() {
		var name, declared string
		var strict bool
		if err := rows.Scan(&name, &declared, &strict); err != nil {
			return nil, err
		}
		out[strings.ToLower(name)] = sqliteColumn(declared, strict)
	}
	return out, rows.Err()
}

// SQLite column affinities.
const (
	affInteger = "INTEGER"
	affReal    = "REAL"
	affNumeric = "NUMERIC"
	affText    = "TEXT"
	affBlob    = "BLOB" // stores every value as is
)

var (
	// sqliteTypeArgs matches the "(12,2)" in a declared type.
	sqliteTypeArgs = regexp.MustCompile(`\(\s*(\d+)\s*(?:,\s*(\d+)\s*)?\)`)
	// sqliteNumber matches text that a NUMERIC-affinity column turns into a number.
	sqliteNumber = regexp.MustCompile(`^[\s\v]*[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?[\s\v]*$`)
)

// sqliteColumn describes a column by its declared type, which SQLite lets be
// any text, using SQLite's affinity rules in order
// (https://sqlite.org/datatype3.html#determination_of_column_affinity).
func sqliteColumn(declared string, strict bool) existingColumn {
	dt := strings.ToLower(declared)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(dt, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("int"):
		return existingColumn{dataType: "integer", affinity: affInteger}
	case has("char", "clob", "text"):
		return existingColumn{dataType: "text", affinity: affText}
	case dt == "" || has("blob") || strict && dt == "any":
		return existingColumn{dataType: "blob", affinity: affBlob}
	case has("real", "floa", "doub"):
		return existingColumn{dataType: "real", affinity: affReal}
	}
	// Everything else has NUMERIC affinity, even DATE, UUID and STRING.
	base, _, _ := strings.Cut(dt, "(")
	ec := existingColumn{dataType: strings.TrimSpace(base), affinity: affNumeric}
	if m := sqliteTypeArgs.FindStringSubmatch(dt); m != nil {
		precision, err := strconv.ParseInt(m[1], 10, 64)
		scale, serr := int64(0), error(nil)
		if m[2] != "" {
			scale, serr = strconv.ParseInt(m[2], 10, 64)
		}
		if err == nil && serr == nil {
			ec.precision = sql.NullInt64{Int64: precision, Valid: true}
			ec.scale = sql.NullInt64{Int64: scale, Valid: true}
		}
	}
	return ec
}

// sqliteChanges reports whether a SQLite column with affinity aff would
// store the clean value v as something else: text that looks like a number,
// or a number with more digits than a 64-bit float holds.
func sqliteChanges(aff string, v any) bool {
	if aff == affText || aff == affBlob {
		return false
	}
	const maxFloatInt = 1 << 53
	switch x := v.(type) {
	case string:
		return sqliteNumber.MatchString(x)
	case int64:
		return aff == affReal && (x > maxFloatInt || x < -maxFloatInt)
	case normalize.Decimal:
		if !sqliteExact(string(x)) {
			return true
		}
		whole, _, _ := strings.Cut(string(x), ".")
		n, err := strconv.ParseInt(whole, 10, 64)
		return aff == affReal && err == nil && (n > maxFloatInt || n < -maxFloatInt)
	}
	return false
}
