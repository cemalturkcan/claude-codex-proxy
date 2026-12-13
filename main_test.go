package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPCommandListsMediaTools(t *testing.T) {
	input := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n")
	var output bytes.Buffer
	if err := run([]string{"mcp"}, input, &output); err != nil {
		t.Fatal(err)
	}
	var response struct{ Result struct{ Tools []Tool } }
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	tools := response.Result.Tools
	if len(tools) != 2 || tools[0].Name != "listen" || tools[1].Name != "watch" {
		t.Fatal(tools)
	}
}
