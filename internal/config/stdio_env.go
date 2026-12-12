package config

import "os"

// inheritedEnvVars are the only variables a stdio server receives from
// Waygate's own environment: enough to find programs, a home directory, a
// locale and a temp dir. Everything else, including the admin token, virtual
// keys and provider keys, stays in Waygate. A server that needs more declares
// it in its env map, where ${VAR} references are expanded. The list follows
// the MCP SDKs' default inherited environment, plus locale, time zone and
// temp dir.
var inheritedEnvVars = []string{
	// Unix
	"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER",
	"LANG", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR",
	// Windows
	"APPDATA", "HOMEDRIVE", "HOMEPATH", "LOCALAPPDATA", "PROCESSOR_ARCHITECTURE",
	"PROGRAMFILES", "SYSTEMDRIVE", "SYSTEMROOT", "TEMP", "TMP", "USERNAME", "USERPROFILE",
}

// StdioProcessEnv builds a stdio server's environment: the inherited basics that are
// set, then the server's declared env, which wins on a clash. A nil lookup
// reads Waygate's own environment.
func StdioProcessEnv(lookup func(string) (string, bool), declared map[string]string) []string {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	env := make([]string, 0, len(inheritedEnvVars)+len(declared))
	for _, k := range inheritedEnvVars {
		if _, ok := declared[k]; ok {
			continue
		}
		if v, ok := lookup(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range declared {
		env = append(env, k+"="+v)
	}
	return env
}
