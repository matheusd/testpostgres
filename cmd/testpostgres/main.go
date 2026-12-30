// Command testpostgres runs a child command against an external PostgreSQL
// database or a temporary verified PostgreSQL 18.4 server.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/matheusd/testpostgres"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "prefetch" {
		if err := prefetch(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	fs := flag.NewFlagSet("testpostgres", flag.ExitOnError)
	cache := fs.String("cache", testpostgres.DefaultArtifactCache(), "verified PostgreSQL artifact cache")
	fs.Parse(os.Args[1:])
	child := fs.Args()
	if len(child) == 0 {
		fmt.Fprintln(os.Stderr, "usage: testpostgres [-cache DIR] -- command [args...]")
		os.Exit(2)
	}
	cfg := testpostgres.RunnerConfig{
		DatabaseURL: os.Getenv(testpostgres.DatabaseURLEnv),
		CacheDir:    *cache,
		Child:       child,
	}
	if err := testpostgres.Run(context.Background(), cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func prefetch(args []string) error {
	fs := flag.NewFlagSet("prefetch", flag.ContinueOnError)
	cache := fs.String("cache", testpostgres.DefaultArtifactCache(), "artifact cache directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	artifact, err := testpostgres.CurrentArtifact()
	if err != nil {
		return err
	}
	path, err := testpostgres.Prefetch(context.Background(), testpostgres.PrefetchOptions{
		CacheDir: *cache,
		Artifact: artifact,
	})
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}
