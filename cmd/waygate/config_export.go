package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/waygate-ai/waygate/internal/state"
	"gopkg.in/yaml.v3"
)

// runConfig executes `waygate config export`. Exit codes: 0 success (no drift
// with --check), 1 drift found with --check, 2 usage or read error.
func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "export" {
		fmt.Fprintln(stderr, "usage: waygate config export [--config F] [--state-file F] [--out F] [--check [--against F]] [--json]")
		return 2
	}
	defaultConfig := os.Getenv("WAYGATE_CONFIG")
	if defaultConfig == "" {
		defaultConfig = "waygate.yaml"
	}
	fs := flag.NewFlagSet("config export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultConfig, "waygate.yaml to start from")
	statePath := fs.String("state-file", os.Getenv("WAYGATE_STATE_FILE"), "State file with runtime changes (default: WAYGATE_STATE_FILE, then server.state_file)")
	outPath := fs.String("out", "", "Write the export here instead of stdout")
	check := fs.Bool("check", false, "Report drift only; exit 1 when the state file changes anything")
	against := fs.String("against", "", "With --check: compare the export to this saved export instead; exit 1 when they differ")
	asJSON := fs.Bool("json", false, "Print a JSON report (drift, new env vars, and the YAML unless --check)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	seedYAML, err := os.ReadFile(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "waygate config export: %v\n", err)
		return 2
	}
	if *statePath == "" {
		var probe struct {
			Server struct {
				StateFile string `yaml:"state_file"`
			} `yaml:"server"`
		}
		_ = yaml.Unmarshal(seedYAML, &probe)
		*statePath = strings.TrimSpace(probe.Server.StateFile)
	}
	var stateJSON []byte
	if *statePath != "" {
		stateJSON, err = os.ReadFile(*statePath)
		if err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "waygate config export: %v\n", err)
			return 2
		}
	}

	exp, err := state.BuildExport(seedYAML, stateJSON)
	if err != nil {
		fmt.Fprintf(stderr, "waygate config export: %v\n", err)
		return 2
	}

	if *against != "" {
		saved, err := os.ReadFile(*against)
		if err != nil {
			fmt.Fprintf(stderr, "waygate config export: %v\n", err)
			return 2
		}
		same := bytes.Equal(saved, exp.YAML)
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"against": *against, "matches": same, "drift": nonNilList(exp.Drift)})
		} else if same {
			fmt.Fprintf(stdout, "no drift: %s matches the live config\n", *against)
		} else {
			fmt.Fprintf(stdout, "drift: %s differs from the live config; run `waygate config export --out %s` to refresh it\n", *against, *against)
		}
		if same {
			return 0
		}
		return 1
	}

	if *asJSON {
		report := map[string]any{"config": *configPath, "state_file": *statePath, "drift": nonNilList(exp.Drift), "new_env_vars": nonNilList(exp.NewEnvVars)}
		if !*check {
			report["yaml"] = string(exp.YAML)
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else if *check {
		if len(exp.Drift) == 0 {
			fmt.Fprintf(stdout, "no drift: %s matches the live state\n", *configPath)
		} else {
			fmt.Fprintf(stdout, "drift: the state file changes %d item(s) relative to %s:\n", len(exp.Drift), *configPath)
			for _, d := range exp.Drift {
				fmt.Fprintf(stdout, "  %s\n", d)
			}
			fmt.Fprintln(stdout, "run `waygate config export` to write the live config")
		}
	}

	if *check {
		if len(exp.Drift) > 0 {
			return 1
		}
		return 0
	}
	if !*asJSON {
		if *outPath != "" {
			if err := os.WriteFile(*outPath, exp.YAML, 0o600); err != nil {
				fmt.Fprintf(stderr, "waygate config export: %v\n", err)
				return 2
			}
		} else {
			_, _ = stdout.Write(exp.YAML)
		}
		if len(exp.NewEnvVars) > 0 {
			fmt.Fprintf(stderr, "note: plain secrets were replaced by new ${VAR} references; set these in .env before using the export: %s\n", strings.Join(exp.NewEnvVars, ", "))
		}
	}
	return 0
}

func nonNilList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
