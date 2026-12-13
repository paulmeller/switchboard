package usage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestModelRPCs(t *testing.T) {
	var out strings.Builder
	raw, err := modelsRPC(strings.NewReader("{\"id\":1,\"result\":{}}\n{\"id\":2,\"result\":{\"data\":[]}}\n"), &out)
	if err != nil || string(raw) != `{"data":[]}` || !strings.Contains(out.String(), `"method":"model/list"`) || strings.Contains(out.String(), "thread") {
		t.Fatal(out.String(), err)
	}
	out.Reset()
	raw, err = initializeRPC(strings.NewReader("{\"id\":1,\"result\":{\"a\":1}}\n"), &out)
	if err != nil || string(raw) != `{"a":1}` || strings.Count(out.String(), "\n") != 1 {
		t.Fatal(out.String(), err)
	}
}

func TestModelParsersDropUnsafeValues(t *testing.T) {
	for tool, body := range map[string]string{
		"codex": `{"data":[{"model":"ok-1"},{"model":"bad id"},{"model":"x@y.com"}],"nextCursor":"more"}`,
		"grok":  `{"_meta":{"modelState":{"availableModels":[{"modelId":"ok-1"},{"modelId":"\u001b[31m"}]}}}`,
		"agy":   "Error: something private\nok-1\tbad@label\n",
	} {
		runner := readFunc(func(context.Context, Operation, []string) ([]byte, error) { return []byte(body), nil })
		list, err := Models(context.Background(), runner, tool, nil)
		if err != nil || len(list.Models) != 1 || list.Models[0].ID != "ok-1" || list.Models[0].Label != "" {
			t.Errorf("%s: %+v %v", tool, list, err)
		}
		if tool == "codex" && list.Complete {
			t.Error("a paged list is not complete")
		}
	}
	empty := readFunc(func(context.Context, Operation, []string) ([]byte, error) { return json.Marshal(map[string]any{}) })
	if _, err := Models(context.Background(), empty, "codex", nil); err == nil {
		t.Error("empty list accepted")
	}
	c, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if list, err := Models(c, nil, "claude", nil); err != nil || list.Complete {
		t.Error("claude list is static and incomplete")
	}
}
