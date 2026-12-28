// Command configschema generates deterministic Draft 2020-12 JSON Schemas for pure Open-Source Memoh 2.0 configs offline.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

const ossSchemaIDBase = "https://raw.githubusercontent.com/felinics/memoh/main/deploy/configs/schemas/"

type schemaTarget struct {
	filename string
	id       string
	title    string
	defaults any
}

func main() {
	outPath := flag.String("out", "deploy/configs", "output directory for pure OSS config JSON Schemas")
	flag.Parse()

	if err := exportConfigSchemas(*outPath); err != nil {
		fmt.Fprintf(os.Stderr, "configschema: %v\n", err)
		os.Exit(1)
	}
}

func exportConfigSchemas(outPath string) error {
	trimmed := strings.TrimSpace(outPath)
	if trimmed == "" {
		return errors.New("-out path is required")
	}

	schemasDir := filepath.Join(filepath.Clean(trimmed), "schemas")
	targets := []schemaTarget{
		{
			filename: "api.schema.json",
			id:       ossSchemaIDBase + "api.schema.json",
			title:    "Memoh 2.0 APIConfig",
			defaults: bootstrap.DefaultAPIConfig(),
		},
		{
			filename: "worker.schema.json",
			id:       ossSchemaIDBase + "worker.schema.json",
			title:    "Memoh 2.0 WorkerProcessConfig",
			defaults: bootstrap.DefaultWorkerProcessConfig(),
		},
		{
			filename: "agent-worker.schema.json",
			id:       ossSchemaIDBase + "agent-worker.schema.json",
			title:    "Memoh 2.0 AgentWorkerConfig",
			defaults: bootstrap.DefaultAgentWorkerConfig(),
		},
		{
			filename: "agent-watchdog.schema.json",
			id:       ossSchemaIDBase + "agent-watchdog.schema.json",
			title:    "Memoh 2.0 AgentWatchdogConfig",
			defaults: bootstrap.DefaultAgentWatchdogConfig(),
		},
		{
			filename: "allinone.schema.json",
			id:       ossSchemaIDBase + "allinone.schema.json",
			title:    "Memoh 2.0 StandaloneConfig",
			defaults: bootstrap.DefaultStandaloneConfig(),
		},
	}

	for _, target := range targets {
		if err := config.WriteJSONSchemaFile(schemasDir, target.filename, target.id, target.title, target.defaults); err != nil {
			return err
		}
	}
	return nil
}
