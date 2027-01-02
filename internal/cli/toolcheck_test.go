package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompareToolContract(t *testing.T) {
	contract := ToolContract{
		Namespaces: map[string][]ContractTool{
			"beelze": {
				{Name: "search", Required: map[string]string{"query": "string"}},
				{Name: "acquire", Required: map[string]string{"url": "string"}},
			},
			"agora": {
				{Name: "post", Required: map[string]string{"headline": "string"}},
			},
		},
	}

	good := []ListedTool{
		{Name: "beelze__search", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)},
		{Name: "beelze__acquire", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`)},
		{Name: "agora__post", InputSchema: json.RawMessage(`{"type":"object","properties":{"headline":{"type":"string"}},"required":["headline"]}`)},
	}
	if issues := CompareToolContract(contract, good); len(issues) != 0 {
		t.Fatalf("expected no issues, got %v", issues)
	}

	// agora has no tools at all (reported once as whole group); beelze is
	// missing acquire and has wrong/extra required args on search.
	bad := []ListedTool{
		{Name: "beelze__search", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"integer"},"limit":{"type":"integer"}},"required":["query","limit"]}`)},
	}
	issues := strings.Join(CompareToolContract(contract, bad), "\n")
	for _, want := range []string{
		`no tools from agora: its server is down or it was renamed`,
		`missing tool "beelze__acquire"`,
		`beelze__search: required argument "query" has type "integer", want "string"`,
		`beelze__search: unexpected required argument "limit" (type "integer")`,
	} {
		if !strings.Contains(issues, want) {
			t.Errorf("issues missing %q:\n%s", want, issues)
		}
	}
	if strings.Contains(issues, `missing tool "agora__post"`) {
		t.Errorf("expected whole-group message for agora instead of per-tool missing:\n%s", issues)
	}
}
