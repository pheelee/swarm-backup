//go:build integration && linux

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/pheelee/swarm-backup/internal/agent"
	"github.com/pheelee/swarm-backup/internal/fixture"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return fmt.Errorf("usage: fixture generate|compare root")
	}
	switch os.Args[1] {
	case "alerts":
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 65536))
			if err != nil {
				http.Error(w, "read alert", http.StatusBadRequest)
				return
			}
			fmt.Printf("alert-received %s\n", body)
			w.WriteHeader(http.StatusNoContent)
		})
		server := &http.Server{Addr: ":8081", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		return server.ListenAndServe()
	case "hold":
		for {
			time.Sleep(time.Hour)
		}
	case "lease":
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		client, err := agent.NewManagerQuiescer("http://sb-manager:8080", os.Getenv("SB_TEST_MANAGER_TOKEN"))
		if err != nil {
			return err
		}
		lease, err := client.AcquireForPurpose(ctx, os.Args[2], os.Getenv("SB_TEST_NODE_ID"), "backup")
		if err != nil {
			return err
		}
		fmt.Println("lease-acquired")
		select {
		case <-time.After(35 * time.Second):
		case <-lease.Context().Done():
			return lease.Context().Err()
		}
		return lease.Release(ctx, nil)
	case "generate":
		if err := fixture.Generate(os.Args[2]); err != nil {
			return err
		}
		manifest, err := fixture.CreateManifest(os.Args[2])
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(manifest)
	case "compare":
		data, err := base64.StdEncoding.DecodeString(os.Getenv("SB_FIXTURE_MANIFEST"))
		if err != nil {
			return err
		}
		var manifest fixture.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return err
		}
		differences, err := fixture.Compare(manifest, os.Args[2])
		if err != nil {
			return err
		}
		if len(differences) != 0 {
			return fmt.Errorf("fixture differences: %+v", differences)
		}
		return nil
	default:
		return fmt.Errorf("unknown fixture operation %q", os.Args[1])
	}
}
