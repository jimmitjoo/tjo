package main

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// sessionDialects maps each database the session store supports to the
// dialect of its migration template. The framework has no SQLite store
// (session.Session switches on the same names), so there is no template for
// one either (#390).
var sessionDialects = map[string]string{
	"postgres":   "postgres",
	"postgresql": "postgres",
	"pgx":        "postgres",
	"mysql":      "mysql",
	"mariadb":    "mysql",
}

func doSession() error {
	rootPath := getRootPath()

	// Prompt for database if not configured
	dbType, err := promptForDatabase()
	if err != nil {
		return err
	}
	dialect, ok := sessionDialects[dbType]
	if !ok {
		return fmt.Errorf("database sessions are supported on postgres, mysql and mariadb, not on %s: set SESSION_TYPE=cookie or SESSION_TYPE=redis instead", dbType)
	}
	dbType = dialect

	// Create migrations directory if needed
	if err := os.MkdirAll(rootPath+"/migrations", 0755); err != nil {
		return err
	}

	fileName := fmt.Sprintf("%d_create_sessions_table", time.Now().UnixMicro())
	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	upFile := rootPath + "/migrations/" + fileName + "." + dbType + ".up.sql"
	downFile := rootPath + "/migrations/" + fileName + "." + dbType + ".down.sql"

	err = copyFileFromTemplate("templates/migrations/"+dbType+"_session.sql", upFile)
	if err != nil {
		return err
	}

	err = copyDataToFile([]byte("DROP TABLE IF EXISTS sessions;"), downFile)
	if err != nil {
		return err
	}

	err = doMigrate("up", "")
	if err != nil {
		return err
	}

	return nil
}
