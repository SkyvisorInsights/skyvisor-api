package main

import (
	"fmt"
	"os"

	"github.com/SkyvisorInsights/skyvisor-api/internal/database"
)

func run() error {
	return database.Migrate(os.Getenv("DATABASE_URL"))
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
