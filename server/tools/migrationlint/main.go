package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	migrationsDir := flag.String("migrations", "server/db/migrations", "path to centralized SQL migrations directory")
	peerMigrations := flag.String("peer-migrations", "", "optional comma-separated peer migration directories checked for duplicate version prefixes")
	domainsDir := flag.String("domains", "server/domains", "path to isolated domains directory")
	settings := flag.String("config", "", "optional JSON schema and table ownership overrides")
	flag.Parse()

	cfg, err := loadConfig(*settings)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrationlint: %v\n", err)
		os.Exit(1)
	}
	if strings.TrimSpace(*peerMigrations) != "" {
		for raw := range strings.SplitSeq(*peerMigrations, ",") {
			if dir := strings.TrimSpace(raw); dir != "" {
				cfg.PeerMigrationDirs = append(cfg.PeerMigrationDirs, dir)
			}
		}
	}
	violations, err := Lint(*migrationsDir, *domainsDir, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrationlint: %v\n", err)
		os.Exit(1)
	}

	if len(violations) > 0 {
		for _, v := range violations {
			fmt.Fprintf(os.Stderr, "%s\n", v.String())
		}
		fmt.Fprintf(os.Stderr, "migrationlint failed with %d violation(s)\n", len(violations))
		os.Exit(1)
	}
}
