// Command configschema generates deterministic Draft 2020-12 JSON Schemas for pure Open-Source Memoh 2.0 configs offline.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

type schemaTarget struct {
	filename string
	title    string
	cfgType  reflect.Type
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
			title:    "Memoh 2.0 APIConfig",
			cfgType:  reflect.TypeFor[bootstrap.APIConfig](),
		},
		{
			filename: "worker.schema.json",
			title:    "Memoh 2.0 WorkerProcessConfig",
			cfgType:  reflect.TypeFor[bootstrap.WorkerProcessConfig](),
		},
		{
			filename: "allinone.schema.json",
			title:    "Memoh 2.0 AllInOneConfig",
			cfgType:  reflect.TypeFor[bootstrap.AllInOneConfig](),
		},
	}

	for _, target := range targets {
		if err := config.WriteJSONSchemaFile(schemasDir, target.filename, target.title, target.cfgType); err != nil {
			return err
		}
	}
	return nil
}
