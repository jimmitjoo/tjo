package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// modelTenancy is what make model was told about the table's tenant (#171).
type modelTenancy int

const (
	tenancyDefault modelTenancy = iota // a tenant's if the app is multi-tenant
	tenancyOwned                       // --tenant
	tenancyShared                      // --shared
)

// doModelArgs is make model with its arguments: one name, and --tenant or
// --shared. Anything else is refused before a file is written, since a
// misread flag makes the wrong kind of table.
func doModelArgs(args []string) error {
	var name string
	flag := tenancyDefault
	for _, a := range args {
		switch {
		case a == "--tenant" || a == "--shared":
			want := tenancyOwned
			if a == "--shared" {
				want = tenancyShared
			}
			if flag != tenancyDefault && flag != want {
				return errors.New("make model: --tenant and --shared cannot both be given")
			}
			flag = want
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("make model: unknown flag %s (it takes --tenant or --shared)", a)
		case name != "":
			return fmt.Errorf("make model: one model at a time, got %q and %q", name, a)
		default:
			name = a
		}
	}
	return doModelWith(name, flag)
}

// tenancyPlan is what make model does about tenancy, decided before any file
// is written: a tenant-owned table the app cannot scope would be queried
// unscoped, so every check comes first.
type tenancyPlan struct {
	owned    bool   // the table is a tenant's
	column   string // the tenant column, from data/tenancy.go
	exists   bool   // data/tenancy.go is there
	wire     bool   // bootstrap.go's data.NewDB(...) needs .WithTenancy(data.Tenancy)
	announce bool   // say whether the table is a tenant's or shared
}

const (
	tenancyFile   = "data/tenancy.go"
	bootstrapFile = "bootstrap.go"
	defaultColumn = "tenant_id"
	tenancyWiring = ".WithTenancy(data.Tenancy)"
)

var (
	tenancyColumnRe = regexp.MustCompile(`Column:\s*"([A-Za-z_][A-Za-z0-9_]*)"`)
	tenancyTablesRe = regexp.MustCompile(`(?s)(Tables:\s*\[\]string\{)(.*?)(\n?[ \t]*\})`)
	newDBCallRe     = regexp.MustCompile(`data\.NewDB\([^()]*\)`)
)

func planTenancy(root string, flag modelTenancy) (tenancyPlan, error) {
	p := tenancyPlan{column: defaultColumn}
	src, err := os.ReadFile(filepath.Join(root, tenancyFile))
	switch {
	case err == nil:
		p.exists = true
	case !errors.Is(err, os.ErrNotExist):
		return p, err
	}
	p.owned = flag == tenancyOwned || (flag == tenancyDefault && p.exists)
	p.announce = p.exists || flag != tenancyDefault
	if !p.owned {
		return p, nil
	}
	if p.exists {
		m := tenancyColumnRe.FindSubmatch(src)
		if m == nil {
			return p, errors.New(tenancyFile + " names no Column, so make model cannot tell which column a tenant's rows carry")
		}
		p.column = string(m[1])
		if !tenancyTablesRe.Match(src) {
			return p, errors.New(tenancyFile + " has no Tables list (Tables: []string{...}) for make model to add the table to")
		}
	}

	dbGo, err := os.ReadFile(filepath.Join(root, "data", "db.go"))
	if err != nil {
		return p, fmt.Errorf("a tenant's model needs data/db.go: %w", err)
	}
	if !strings.Contains(string(dbGo), "func (db DB) WithTenancy(") {
		return p, errors.New("data/db.go has no WithTenancy, so a tenant's model would be queried unscoped: " +
			"add the tenancy field and the WithTenancy method from a project made by this tjo (see docs/multi-tenancy.md, \"Generated code\"), or pass --shared")
	}

	boot, err := os.ReadFile(filepath.Join(root, bootstrapFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	if strings.Contains(string(boot), tenancyWiring) {
		return p, nil
	}
	calls := newDBCallRe.FindAll(boot, -1)
	if len(calls) != 1 {
		return p, fmt.Errorf("make model cannot find the one data.NewDB(...) in %s to hand the models their tenancy: "+
			"add %s after it where the models are made, as in data.New(data.NewDB(pool, dbType)%s), and run make model again",
			bootstrapFile, tenancyWiring, tenancyWiring)
	}
	p.wire = true
	return p, nil
}

// apply writes data/tenancy.go, or adds table to it, and wires bootstrap.go.
func (p tenancyPlan) apply(root, table string) error {
	if !p.owned {
		return nil
	}
	path := filepath.Join(root, tenancyFile)
	if !p.exists {
		raw, err := templateFS.ReadFile("templates/data/tenancy.go.txt")
		if err != nil {
			return err
		}
		out := strings.NewReplacer("$COLUMN$", p.column, "$TABLE$", table).Replace(string(raw))
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			return err
		}
	} else {
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if out, changed := addTenancyTable(string(src), table); changed {
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				return err
			}
		}
	}
	if !p.wire {
		return nil
	}
	bootPath := filepath.Join(root, bootstrapFile)
	boot, err := os.ReadFile(bootPath)
	if err != nil {
		return err
	}
	out := newDBCallRe.ReplaceAllStringFunc(string(boot), func(call string) string { return call + tenancyWiring })
	return os.WriteFile(bootPath, []byte(out), 0o644)
}

// addTenancyTable adds table to the Tables list of a data/tenancy.go, unless
// it is there already.
func addTenancyTable(src, table string) (string, bool) {
	m := tenancyTablesRe.FindStringSubmatchIndex(src)
	if m == nil {
		return src, false
	}
	list := src[m[4]:m[5]]
	if regexp.MustCompile(`"` + regexp.QuoteMeta(table) + `"`).MatchString(list) {
		return src, false
	}
	entry := "\n\t\t\"" + table + "\","
	if strings.TrimSpace(list) != "" && !strings.HasSuffix(strings.TrimRight(list, " \t\n"), ",") {
		entry = "," + entry
	}
	end := m[4] + len(strings.TrimRight(list, " \t\n"))
	return src[:end] + entry + src[end:], true
}

// tenantMigrationLines adds the tenant column and its index to the commented
// CREATE TABLE of a new migration.
func tenantMigrationLines(file, dialect, table, column string) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	colType := map[string]string{
		"postgres": "VARCHAR(191)",
		// A static file cannot ask the server which exact collation it has.
		// utf8mb4_bin ignores trailing spaces; MySQL 8 has utf8mb4_0900_bin
		// and MariaDB 10.10+ utf8mb4_nopad_bin, which do not.
		"mysql":  "VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin",
		"sqlite": "TEXT",
	}[dialect]
	lines := strings.Split(string(content), "\n")
	var out []string
	added := false
	for _, l := range lines {
		out = append(out, l)
		if !added && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(l, "--")), "id ") {
			out = append(out, "--   "+column+" "+colType+" NOT NULL,")
			added = true
		}
	}
	text := strings.Join(out, "\n")
	text = strings.TrimRight(text, "\n") + "\n\n" +
		"-- " + table + " belongs to a tenant (data/tenancy.go): every query on it is\n" +
		"-- scoped to one, so the index starts with " + column + " (#171).\n" +
		"-- CREATE INDEX " + table + "_" + column + " ON " + table + " (" + column + ", id);\n"
	if dialect == "mysql" {
		text = strings.Replace(text, "-- CREATE INDEX", "-- On MySQL and MariaDB, utf8mb4_bin ignores trailing spaces; use\n-- utf8mb4_0900_bin (MySQL 8) or utf8mb4_nopad_bin (MariaDB 10.10+) where\n-- the server has it.\n-- CREATE INDEX", 1)
	}
	return os.WriteFile(file, []byte(text), 0o644)
}
