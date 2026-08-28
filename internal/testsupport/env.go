package testsupport

import "os"

func envDatabaseURL() string { return os.Getenv("TEST_DATABASE_URL") }
