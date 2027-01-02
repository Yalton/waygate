package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

type ToolContract struct {
	Namespaces map[string][]ContractTool `json:"namespaces"`
}

type ContractTool struct {
	Name     string            `json:"name"`
	Required map[string]string `json:"required,omitempty"`
}

type ListedTool struct {
	Name        string          `json:"name"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

const toolContractRepairNote = "Repair: bring the tool back on its upstream server, or change the programs and skills that use it and then update the contract list. Never edit the contract list alone just to get a green check."

// RunToolCheckCommand checks a running Waygate's /mcp tools/list against a
// checked-in contract file. Address and key come only from WAYGATE_URL and
// WAYGATE_KEY and are never printed. Transient errors or missing groups are
// retried up to --retries times (default 3, 1m apart); only the last try's
// failure is reported.
func RunToolCheckCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("tool-check", flag.ContinueOnError)
	contractPath := fs.String("contract", "internal/cli/agent_tool_contract.json", "path to agent tool contract JSON")
	retries := fs.Int("retries", 3, "total attempts before failing")
	retryWait := fs.Duration("retry-wait", time.Minute, "wait between attempts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *retries < 1 {
		*retries = 1
	}
	baseURL := strings.TrimSpace(os.Getenv("WAYGATE_URL"))
	key := strings.TrimSpace(os.Getenv("WAYGATE_KEY"))
	if baseURL == "" || key == "" {
		return errors.New("WAYGATE_URL and WAYGATE_KEY must be set in the environment")
	}

	rawContract, err := os.ReadFile(*contractPath)
	if err != nil {
		return fmt.Errorf("read contract %s: %w", *contractPath, err)
	}
	var contract ToolContract
	if err := json.Unmarshal(rawContract, &contract); err != nil {
		return fmt.Errorf("parse contract %s: %w", *contractPath, err)
	}

	var lastErr error
	for attempt := 1; attempt <= *retries; attempt++ {
		if attempt > 1 && *retryWait > 0 {
			time.Sleep(*retryWait)
		}
		lastErr = checkLiveOnce(baseURL, key, contract)
		if lastErr == nil {
			fmt.Fprintf(stdout, "tool-check: ok (%d tools verified)\n", countContractTools(contract))
			return nil
		}
	}
	return lastErr
}

func checkLiveOnce(baseURL, key string, contract ToolContract) error {
	rawResp, err := postMCPToolsList(baseURL, key)
	if err != nil {
		return err
	}
	var rpc struct {
		Result struct {
			Tools []ListedTool `json:"tools"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &rpc); err != nil {
		return fmt.Errorf("waygate returned invalid tools/list JSON: %w", err)
	}
	if rpc.Error != nil {
		return fmt.Errorf("waygate tools/list failed (code %d): %s", rpc.Error.Code, rpc.Error.Message)
	}
	if issues := CompareToolContract(contract, rpc.Result.Tools); len(issues) > 0 {
		return fmt.Errorf("tool contract check failed:\n- %s\n\n%s", strings.Join(issues, "\n- "), toolContractRepairNote)
	}
	return nil
}

// CompareToolContract returns every mismatch between contract and live tools.
// If a namespace has no tools at all in live, it reports that once rather than
// listing every tool in the namespace.
func CompareToolContract(contract ToolContract, live []ListedTool) []string {
	byName := make(map[string]ListedTool, len(live))
	nsPresent := make(map[string]bool)
	for _, t := range live {
		byName[t.Name] = t
		if ns, _, ok := strings.Cut(t.Name, "__"); ok {
			nsPresent[ns] = true
		}
	}
	var issues []string
	namespaces := make([]string, 0, len(contract.Namespaces))
	for ns := range contract.Namespaces {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	for _, ns := range namespaces {
		if !nsPresent[ns] {
			issues = append(issues, fmt.Sprintf("no tools from %s: its server is down or it was renamed", ns))
			continue
		}
		for _, ct := range contract.Namespaces[ns] {
			full := ns + "__" + ct.Name
			got, ok := byName[full]
			if !ok {
				issues = append(issues, fmt.Sprintf("missing tool %q", full))
				continue
			}
			issues = append(issues, compareToolSchema(full, ct.Required, got.InputSchema)...)
		}
	}
	return issues
}

func compareToolSchema(full string, wantReq map[string]string, rawSchema json.RawMessage) []string {
	var schema struct {
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if len(rawSchema) > 0 {
		if err := json.Unmarshal(rawSchema, &schema); err != nil {
			return []string{fmt.Sprintf("%s: invalid inputSchema JSON: %v", full, err)}
		}
	}
	gotReq := make(map[string]bool, len(schema.Required))
	for _, r := range schema.Required {
		gotReq[r] = true
	}
	propType := func(arg string) string {
		t := schema.Properties[arg].Type
		if s, ok := t.(string); ok {
			return s
		}
		if t == nil {
			return ""
		}
		b, _ := json.Marshal(t)
		return string(b)
	}

	var issues []string
	wantNames := make([]string, 0, len(wantReq))
	for arg := range wantReq {
		wantNames = append(wantNames, arg)
	}
	sort.Strings(wantNames)
	for _, arg := range wantNames {
		if !gotReq[arg] {
			issues = append(issues, fmt.Sprintf("%s: missing required argument %q (want type %q)", full, arg, wantReq[arg]))
			continue
		}
		if gotType := propType(arg); gotType != wantReq[arg] {
			issues = append(issues, fmt.Sprintf("%s: required argument %q has type %q, want %q", full, arg, gotType, wantReq[arg]))
		}
	}
	gotNames := slices.Clone(schema.Required)
	sort.Strings(gotNames)
	for _, arg := range gotNames {
		if _, ok := wantReq[arg]; !ok {
			issues = append(issues, fmt.Sprintf("%s: unexpected required argument %q (type %q)", full, arg, propType(arg)))
		}
	}
	return issues
}

func countContractTools(c ToolContract) int {
	n := 0
	for _, tools := range c.Namespaces {
		n += len(tools)
	}
	return n
}
