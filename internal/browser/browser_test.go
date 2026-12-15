package browser

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/xiaotianxt/mon/internal/graphql"
	"github.com/xiaotianxt/mon/internal/jsonx"
)

type toolCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// reply is one fake tools/call result; structured is omitted when nil.
type reply struct {
	text       string
	structured any
	isError    bool
}

// fakeBro answers tools/call with handler and records every call.
type fakeBro struct {
	mu    sync.Mutex
	calls []toolCall
}

func (f *fakeBro) start(t *testing.T, handler func(toolCall) reply) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Method string   `json:"method"`
			Params toolCall `json:"params"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("bad request: %v", err)
		}
		if req.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "test-session")
			_, _ = io.WriteString(w, `{"result":{}}`)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, req.Params)
		f.mu.Unlock()
		rep := handler(req.Params)
		result := map[string]any{
			"content": []any{map[string]any{"type": "text", "text": rep.text}},
			"isError": rep.isError,
		}
		if rep.structured != nil {
			result["structuredContent"] = rep.structured
		}
		w.Header().Set("Content-Type", "text/event-stream")
		body, _ := json.Marshal(map[string]any{"result": result})
		_, _ = io.WriteString(w, "event: message\ndata: "+string(body)+"\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// evaluated is browser.act's structured result for one evaluate step whose
// page expression resolved to the JSON string encoded.
func evaluated(encoded string) reply {
	return reply{text: "targetId: t1\nevaluated: …", structured: map[string]any{
		"targetId": "t1", "status": "ok",
		"results": []any{map[string]any{"type": "evaluate", "result": encoded}},
	}}
}

func testMCP(endpoint string) *mcp {
	return &mcp{http: http.DefaultClient, endpoint: endpoint, token: "test-only", sessionID: "test-session"}
}

func testClient(endpoint string) *Client {
	return &Client{mcp: testMCP(endpoint), targetID: "t1", tabID: 42, browserID: "test-browser"}
}

func TestClosesTargetAfterSuccessAndOperationError(t *testing.T) {
	for _, failOperation := range []bool{false, true} {
		var bro fakeBro
		srv := bro.start(t, func(toolCall) reply { return reply{text: "closed t1"} })
		opErr := errors.New("original operation error")

		err := testClient(srv.URL).Run(func(*Client) error {
			if failOperation {
				return opErr
			}
			return nil
		})

		want := error(nil)
		if failOperation {
			want = opErr
		}
		if err != want {
			t.Fatalf("Run returned %v, want %v", err, want)
		}
		if len(bro.calls) != 1 || bro.calls[0].Name != "browser.close" {
			t.Fatalf("calls = %+v", bro.calls)
		}
		if got := jsonx.Compact(bro.calls[0].Arguments); got != `{"targetId":"t1"}` {
			t.Fatalf("close args = %s", got)
		}
	}
}

func TestCleanupFailureDoesNotChangeSuccessfulOperation(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	if err := testClient(srv.URL).Run(func(*Client) error { return nil }); err != nil {
		t.Fatalf("cleanup failure leaked into result: %v", err)
	}
}

func TestGraphQLUsesOneEvaluateStep(t *testing.T) {
	var bro fakeBro
	srv := bro.start(t, func(call toolCall) reply {
		return evaluated(`{"state":"done","ok":true,"status":200,"statusText":"OK","text":"{\"data\":{\"n\":12345678901234567890}}"}`)
	})

	data, err := testClient(srv.URL).GraphQL("Example", "query Example { n }", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if got := jsonx.Compact(data); got != `{"n":12345678901234567890}` {
		t.Fatalf("data = %s (number precision must survive)", got)
	}
	if len(bro.calls) != 1 || bro.calls[0].Name != "browser.act" {
		t.Fatalf("calls = %+v", bro.calls)
	}
	args := bro.calls[0].Arguments
	steps, _ := args["steps"].([]any)
	if args["targetId"] != "t1" || len(steps) != 1 || jsonx.Get(steps[0], "type") != "evaluate" {
		t.Fatalf("args = %s", jsonx.Compact(args))
	}
	code, _ := jsonx.String(jsonx.Get(steps[0], "code"))
	if !strings.Contains(code, `"operationName":"Example"`) || strings.Contains(code, "__REQUEST__") {
		t.Fatalf("request not embedded in script: %s", code)
	}
}

func TestGraphQLReturnsTypedResponseErrors(t *testing.T) {
	var bro fakeBro
	srv := bro.start(t, func(toolCall) reply {
		return evaluated(`{"state":"done","ok":false,"status":400,"statusText":"Bad Request","text":"{\"errors\":[{\"message\":\"Something went wrong\"}]}"}`)
	})
	_, err := testClient(srv.URL).GraphQL("Example", "query Example { n }", map[string]any{})
	var responseErr *graphql.ResponseError
	if !errors.As(err, &responseErr) || responseErr.Class() != graphql.SchemaIncompatible {
		t.Fatalf("err = %v", err)
	}
}

func TestGraphQLReportsHTTPAndBrowserFailures(t *testing.T) {
	for _, tc := range []struct{ reply, want string }{
		{`{"state":"done","ok":false,"status":401,"statusText":"Unauthorized","text":"{\"detail\":\"Not logged in\"}"}`, "HTTP 401 Unauthorized: Not logged in"},
		{`{"state":"done","ok":false,"status":502,"statusText":"Bad Gateway","text":"<html>upstream down</html>"}`, "HTTP 502 Bad Gateway: <html>upstream down</html>"},
		{`{"state":"error","error":"Failed to fetch"}`, "failed before response: Failed to fetch"},
		{`{"state":"weird"}`, "unexpected state"},
	} {
		var bro fakeBro
		srv := bro.start(t, func(toolCall) reply { return evaluated(tc.reply) })
		_, err := testClient(srv.URL).GraphQL("Example", "query Example { n }", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("err = %v, want %q", err, tc.want)
		}
	}
}

func TestToolErrorsSurface(t *testing.T) {
	var bro fakeBro
	srv := bro.start(t, func(toolCall) reply {
		return reply{text: "failed at step 1 (evaluate): tool call timed out", isError: true}
	})
	_, err := testClient(srv.URL).GraphQL("Example", "query Example { n }", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "bro browser.act failed: failed at step 1 (evaluate): tool call timed out") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpensAndWaitsForTabWhenNoMonarchTabExists(t *testing.T) {
	var bro fakeBro
	probes := 0
	srv := bro.start(t, func(call toolCall) reply {
		switch call.Name {
		case "tabs_context":
			return reply{text: "browserId: b1\nTabs (1):\n  * [7] https://example.com\n"}
		case "browser.open":
			return reply{text: "targetId: t9", structured: map[string]any{"targetId": "t9", "tabId": 99, "url": "about:blank"}}
		case "browser.act":
			probes++
			if probes == 1 {
				return reply{text: "failed at step 1 (evaluate): Execution context was destroyed.", isError: true}
			}
			if probes == 2 {
				return evaluated(`{"href":"about:blank","readyState":"complete"}`)
			}
			return evaluated(`{"href":"https://app.monarch.com/dashboard","readyState":"interactive"}`)
		}
		return reply{text: "unexpected tool", isError: true}
	})

	client, err := findMonarchTab(testMCP(srv.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	if client.targetID != "t9" || client.tabID != 99 || client.browserID != "b1" || probes != 3 {
		t.Fatalf("client = %+v probes = %d", client, probes)
	}
	if got := jsonx.Compact(bro.calls[1].Arguments); got != `{"active":false,"browserId":"b1","observe":false,"url":"https://app.monarch.com/dashboard"}` {
		t.Fatalf("open args = %s", got)
	}
}

func TestAttachesExistingMonarchTab(t *testing.T) {
	var bro fakeBro
	srv := bro.start(t, func(call toolCall) reply {
		if call.Name == "browser.attach" {
			return reply{text: "targetId: t3", structured: map[string]any{"targetId": "t3", "tabId": 99, "url": "https://app.monarch.com/transactions"}}
		}
		return reply{text: "browserId: b1\nTabs (2):\n  * [42] https://example.com\n    [99] https://app.monarch.com/transactions\n"}
	})
	client, err := findMonarchTab(testMCP(srv.URL), "explicit")
	if err != nil {
		t.Fatal(err)
	}
	if client.targetID != "t3" || client.tabID != 99 || client.browserID != "explicit" || len(bro.calls) != 2 {
		t.Fatalf("client = %+v calls = %+v", client, bro.calls)
	}
	if got := jsonx.Compact(bro.calls[1].Arguments); got != `{"browserId":"explicit","observe":false,"tabId":99}` {
		t.Fatalf("attach args = %s", got)
	}
}

func TestParsesBrowserID(t *testing.T) {
	if got := parseBrowserID("browserId: abc\nTabs (1):"); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

func TestParsesActiveMonarchTabFromContext(t *testing.T) {
	text := "browserId: b1\nActive tab: https://app.monarch.com/dashboard (ID: 42)\nTabs (2):\n  * [42] https://app.monarch.com/dashboard\n    [99] https://example.com\n"
	tab, ok := parseTabsContext(text)
	if !ok || tab != (browserTab{id: 42, url: "https://app.monarch.com/dashboard", active: true}) {
		t.Fatalf("got %+v %v", tab, ok)
	}
}

func TestPrefersMonarchTabWhenActiveTabIsElsewhere(t *testing.T) {
	text := "browserId: b1\nTabs (2):\n  * [42] https://example.com\n    [99] https://app.monarch.com/transactions\n"
	tab, ok := parseTabsContext(text)
	if !ok || tab != (browserTab{id: 99, url: "https://app.monarch.com/transactions"}) {
		t.Fatalf("got %+v %v", tab, ok)
	}
}

func TestParsesSSEResponseData(t *testing.T) {
	parsed, err := parseSSEOrJSON("event: message\ndata: {\"result\":{\"ok\":true}}\n\n")
	if err != nil || jsonx.Get(parsed, "result", "ok") != true {
		t.Fatalf("got %v %v", parsed, err)
	}
}

func TestSkipsSSEPrimingEvent(t *testing.T) {
	parsed, err := parseSSEOrJSON("data: \nid: 0\nretry: 3000\n\ndata: {\"result\":{\"ok\":true}}\n\n")
	if err != nil || jsonx.Get(parsed, "result", "ok") != true {
		t.Fatalf("got %v %v", parsed, err)
	}
}
