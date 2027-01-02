package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompareToolContract(t *testing.T) {
	contract := ToolContract{
		Namespaces: map[string][]ContractTool{
			"beelze": {{Name: "search", Required: map[string]string{"query": "string"}}},
			"agora":  {{Name: "post", Required: map[string]string{"headline": "string"}}},
		},
	}

	good := []ListedTool{
		{Name: "beelze__search", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)},
		{Name: "agora__post", InputSchema: json.RawMessage(`{"type":"object","properties":{"headline":{"type":"string"}},"required":["headline"]}`)},
	}
	if issues := CompareToolContract(contract, good); len(issues) != 0 {
		t.Fatalf("expected no issues, got %v", issues)
	}

	bad := []ListedTool{
		{Name: "beelze__search", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"integer"},"limit":{"type":"integer"}},"required":["query","limit"]}`)},
	}
	issues := strings.Join(CompareToolContract(contract, bad), "\n")
	for _, want := range []string{
		`missing tool "agora__post"`,
		`beelze__search: required argument "query" has type "integer", want "string"`,
		`beelze__search: unexpected required argument "limit" (type "integer")`,
	} {
		if !strings.Contains(issues, want) {
			t.Errorf("issues missing %q:\n%s", want, issues)
		}
	}
}
