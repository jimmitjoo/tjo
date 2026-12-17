package main

import (
	"log"
	"myapp/data"
	"myapp/handlers"
	"myapp/middleware"
	"os"

	"github.com/jimmitjoo/tjo"
)

func initApplication() *application {
	path, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}

	// Initialize Tjo framework, with views and migrations from the binary
	// (see embed.go). Editing a template needs a rebuild; tjo run does that.
	app := &tjo.Tjo{Views: sub("views"), Migrations: sub("migrations")}
	err = app.New(path)
	if err != nil {
		log.Fatal(err)
	}

	app.AppName = "myapp"

	// Initialize models if a database is configured.
	var models data.Models
	if app.Data.DB.Pool != nil {
		models, err = data.New(data.NewDB(app.Data.DB.Pool, app.Config.Database.Type))
		if err != nil {
			log.Fatal(err)
		}
	}

	myMiddleware := &middleware.Middleware{
		App:    app,
		Models: models,
	}

	myHandlers := &handlers.Handlers{
		App:    app,
		Models: models,
	}

	a := &application{
		App:        app,
		Handlers:   myHandlers,
		Middleware: myMiddleware,
	}

	a.App.HTTP.Router = a.routes()

	return a
}
