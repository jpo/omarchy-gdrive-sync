package main

import (
	"os"

	"github.com/jpo/gdrive-sync/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
