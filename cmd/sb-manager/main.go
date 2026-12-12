package main

import (
	"os"

	"github.com/pheelee/swarm-backup/internal/command"
)

func main() {
	os.Exit(command.Run("sb-manager", os.Args[1:]))
}
