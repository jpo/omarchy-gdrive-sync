package main

import (
	"os"

	"github.com/jpo/omarchy-gdrive-sync/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
