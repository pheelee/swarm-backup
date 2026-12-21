package main

import (
	"log"
	"os"

	"github.com/pheelee/swarm-backup/internal/ui"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "health" {
		os.Exit(0)
	}
	server, err := ui.NewFromEnv()
	if err != nil {
		log.Fatalf("swarm-backup-ui: %v", err)
	}
	if err := server.ListenAndServe(); err != nil {
		log.Printf("swarm-backup-ui stopped: %v", err)
		os.Exit(1)
	}
}
