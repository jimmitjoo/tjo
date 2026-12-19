package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jimmitjoo/tjo/core"
)

func doMigrate(arg2, arg3 string) error {
	dsn := getDSN()
	rootPath := getRootPath()

	switch arg2 {
	case "up":
		if arg3 == "" || arg3 == "all" {
			return core.MigrateUp(rootPath, dsn)
		}
		n, err := parseMigrationSteps(arg3)
		if err != nil {
			return err
		}
		return core.MigrateSteps(n, rootPath, dsn)
	case "down":
		if arg3 == "all" {
			return core.MigrateDownAll(rootPath, dsn)
		}
		if arg3 == "" {
			return core.MigrateSteps(-1, rootPath, dsn)
		}
		n, err := parseMigrationSteps(arg3)
		if err != nil {
			return err
		}
		return core.MigrateSteps(-n, rootPath, dsn)
	case "reset":
		if err := core.MigrateDownAll(rootPath, dsn); err != nil {
			return err
		}
		return core.MigrateUp(rootPath, dsn)
	default:
		showHelp()
	}
	return nil
}

func parseMigrationSteps(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid migration steps %q: must be a positive integer", raw)
	}
	return n, nil
}
