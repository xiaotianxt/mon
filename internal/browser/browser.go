// Package browser runs Monarch GraphQL inside a logged-in browser tab via bro.
package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/xiaotianxt/mon/internal/graphql"
	"github.com/xiaotianxt/mon/internal/jsonx"
)

const monarchAppPrefix = "https://app.monarch.com/"

const (
	// fetchTimeout aborts the in-page fetch before bro's 30s tool-call
	// timeout, so a slow request surfaces as a browser error with context.
	fetchTimeout      = 25 * time.Second
	pageReadyTimeout  = 20 * time.Second
	pageReadyInterval = 100 * time.Millisecond
)

type Options struct {
	// TabID selects an explicit tab; nil discovers or opens a Monarch tab.
	TabID         *uint64
	BrowserID     string
	MCPURL        string
	SettingsFile  string
	ClientVersion string
}

// Client drives one bro target: a tab mon opened with browser.open, or an
// existing tab it attached with browser.attach. Targets live in the MCP session.
type Client struct {
	mcp       *mcp
	targetID  string
	tabID     uint64
	browserID string
}

func Connect(opts Options) (*Client, error) {
	m, err := connectMCP(opts.MCPURL, opts.SettingsFile, opts.ClientVersion)
	if err != nil {
		return nil, err
	}
	if opts.TabID != nil {
		return attachTab(m, *opts.TabID, opts.BrowserID)
	}
	return findMonarchTab(m, opts.BrowserID)
}

// Run executes op and then closes the target: bro closes a tab mon opened and
// only releases an attached tab, leaving it open. Cleanup failure is only a
// warning so it never changes the outcome of a mutation.
func (c *Client) Run(op func(*Client) error) error {
	err := op(c)
	if closeErr := c.closeTarget(); closeErr != nil {
		fmt.Fprintf(os.Stderr, "mon: warning: could not close bro target %s (tab %d): %v\n", c.targetID, c.tabID, closeErr)
	}
	return err
}

func (c *Client) TabID() uint64 { return c.tabID }

// BrowserID is empty when bro did not report one.
func (c *Client) BrowserID() string { return c.browserID }

func (c *Client) GraphQL(operation, query string, variables any) (any, error) {
	return c.GraphQLFullOrData(operation, query, variables, false)
}

// fetchScript runs one GraphQL request in the page and resolves to its outcome
// as a JSON string. bro awaits the promise, so a request costs a single MCP
// round trip. The body stays raw text because parsing it in the page or in bro
// would round large numbers; mon decodes it with number precision intact.
const fetchScript = `(async () => {
  const request = __REQUEST__;
  const headers = {
    accept: "application/json",
    "content-type": "application/json",
    "client-platform": "web"
  };
  const csrfMatch = document.cookie.match(/(?:^|;\s*)csrftoken=([^;]+)/);
  if (csrfMatch) headers["x-csrftoken"] = decodeURIComponent(csrfMatch[1]);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), __TIMEOUT_MS__);
  try {
    const response = await fetch("https://api.monarch.com/graphql", {
      method: "POST",
      credentials: "include",
      headers,
      body: JSON.stringify(request),
      signal: controller.signal
    });
    return JSON.stringify({
      state: "done",
      ok: response.ok,
      status: response.status,
      statusText: response.statusText,
      text: await response.text()
    });
  } catch (error) {
    return JSON.stringify({ state: "error", error: error && error.message ? error.message : String(error) });
  } finally {
    clearTimeout(timer);
  }
})()`

// GraphQLFullOrData returns the whole response body when full is set, and its
// data member otherwise. Top-level GraphQL errors are returned as *graphql.ResponseError.
func (c *Client) GraphQLFullOrData(operation, query string, variables any, full bool) (any, error) {
	request, err := json.Marshal(map[string]any{
		"operationName": operation,
		"variables":     variables,
		"query":         query,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode GraphQL request: %w", err)
	}
	code := strings.NewReplacer(
		"__REQUEST__", string(request),
		"__TIMEOUT_MS__", strconv.FormatInt(fetchTimeout.Milliseconds(), 10),
	).Replace(fetchScript)

	value, err := c.evaluateJSON(code)
	if err != nil {
		return nil, fmt.Errorf("browser GraphQL %s failed: %w", operation, err)
	}

	state, _ := jsonx.String(jsonx.Get(value, "state"))
	switch state {
	case "done":
	case "error":
		message, ok := jsonx.String(jsonx.Get(value, "error"))
		if !ok {
			message = "unknown browser error"
		}
		return nil, fmt.Errorf("browser GraphQL %s failed before response: %s", operation, message)
	default:
		return nil, fmt.Errorf("browser GraphQL %s ended in unexpected state: %s", operation, jsonx.Compact(value))
	}

	status := 0
	if s, ok := jsonx.Uint(jsonx.Get(value, "status")); ok && s <= 0xFFFF {
		status = int(s)
	}
	text, _ := jsonx.String(jsonx.Get(value, "text"))
	body, bodyErr := jsonx.Decode([]byte(text))
	hasBody := bodyErr == nil

	if hasBody {
		responseErr, err := graphql.ParseResponseError(operation, status, body)
		if err != nil {
			return nil, err
		}
		if responseErr != nil {
			return nil, responseErr
		}
	}

	if ok, _ := jsonx.Bool(jsonx.Get(value, "ok")); !ok {
		statusText, _ := jsonx.String(jsonx.Get(value, "statusText"))
		detail, found := jsonx.String(jsonx.Get(body, "detail"))
		if !found {
			detail = truncate(strings.TrimSpace(text), 4000)
		}
		if detail == "" {
			detail = "no response detail"
		}
		return nil, fmt.Errorf("browser GraphQL %s failed with HTTP %d %s: %s. Refresh or log in to Monarch in the browser, then retry.",
			operation, status, statusText, detail)
	}

	if !hasBody {
		return nil, errors.New("browser GraphQL response did not contain a JSON body")
	}
	if full {
		return body, nil
	}
	data, ok := jsonx.Lookup(body, "data")
	if !ok {
		return nil, fmt.Errorf("browser GraphQL %s response missing data", operation)
	}
	return data, nil
}

// evaluateJSON runs code, which must resolve to a JSON string, in one
// browser.act evaluate step and decodes that string.
func (c *Client) evaluateJSON(code string) (any, error) {
	result, err := c.mcp.callToolStructured("browser.act", map[string]any{
		"targetId": c.targetID,
		"steps":    []any{map[string]any{"type": "evaluate", "code": code}},
	})
	if err != nil {
		return nil, err
	}
	var step any
	if results, _ := jsonx.Get(result, "results").([]any); len(results) == 1 {
		step = results[0]
	}
	encoded, ok := jsonx.String(jsonx.Get(step, "result"))
	if !ok {
		return nil, fmt.Errorf("bro evaluate in tab %d did not return a JSON string: %s", c.tabID, jsonx.Compact(result))
	}
	value, err := jsonx.Decode([]byte(encoded))
	if err != nil {
		return nil, fmt.Errorf("bro evaluate in tab %d returned invalid JSON: %w", c.tabID, err)
	}
	return value, nil
}

// waitForMonarchPage polls until a freshly opened tab has committed a Monarch
// document; evaluating earlier would run on about:blank or a page about to be
// replaced. Evaluation errors while the tab navigates are expected and retried.
func (c *Client) waitForMonarchPage() error {
	const probe = `JSON.stringify({ href: location.href, readyState: document.readyState })`
	deadline := time.Now().Add(pageReadyTimeout)
	var lastErr error
	for {
		value, err := c.evaluateJSON(probe)
		if err == nil {
			href, _ := jsonx.String(jsonx.Get(value, "href"))
			readyState, _ := jsonx.String(jsonx.Get(value, "readyState"))
			if isMonarchURL(href) && readyState != "loading" {
				return nil
			}
			lastErr = fmt.Errorf("tab is at %q (%s)", href, readyState)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Monarch tab %d to load: %w", c.tabID, lastErr)
		}
		time.Sleep(pageReadyInterval)
	}
}

func (c *Client) closeTarget() error {
	_, err := c.mcp.callToolText("browser.close", map[string]any{"targetId": c.targetID})
	return err
}

// findMonarchTab attaches an existing Monarch tab and otherwise opens a
// background tab, which Run closes when the command finishes.
func findMonarchTab(m *mcp, requestedBrowserID string) (*Client, error) {
	contextArgs := map[string]any{"all": true}
	if requestedBrowserID != "" {
		contextArgs["browserId"] = requestedBrowserID
	}
	text, err := m.callToolText("tabs_context", contextArgs)
	if err != nil {
		return nil, err
	}

	browserID := requestedBrowserID
	if browserID == "" {
		browserID = parseBrowserID(text)
	}
	if tab, ok := parseTabsContext(text); ok {
		return attachTab(m, tab.id, browserID)
	}

	const hint = "open https://app.monarch.com/dashboard in your browser (Helium or Chrome) and retry"
	client, err := startTarget(m, "browser.open", map[string]any{"url": monarchAppPrefix + "dashboard", "active": false}, browserID)
	if err != nil {
		return nil, fmt.Errorf("no Monarch browser tab found and opening one failed (%w); %s", err, hint)
	}
	if err := client.waitForMonarchPage(); err != nil {
		if closeErr := client.closeTarget(); closeErr != nil {
			return nil, fmt.Errorf("%w; closing the opened tab also failed: %v", err, closeErr)
		}
		return nil, err
	}
	return client, nil
}

func attachTab(m *mcp, tabID uint64, browserID string) (*Client, error) {
	client, err := startTarget(m, "browser.attach", map[string]any{"tabId": tabID}, browserID)
	if err != nil {
		return nil, fmt.Errorf("failed to attach Monarch tab %d: %w", tabID, err)
	}
	return client, nil
}

// startTarget calls browser.open or browser.attach without the first
// observation, which mon never reads.
func startTarget(m *mcp, tool string, args map[string]any, browserID string) (*Client, error) {
	args["observe"] = false
	if browserID != "" {
		args["browserId"] = browserID
	}
	result, err := m.callToolStructured(tool, args)
	if err != nil {
		return nil, err
	}
	targetID, okTarget := jsonx.String(jsonx.Get(result, "targetId"))
	tabID, okTab := jsonx.Uint(jsonx.Get(result, "tabId"))
	if !okTarget || targetID == "" || !okTab {
		return nil, fmt.Errorf("bro %s returned an unrecognized result: %s", tool, jsonx.Compact(result))
	}
	return &Client{mcp: m, targetID: targetID, tabID: tabID, browserID: browserID}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

type browserTab struct {
	id     uint64
	url    string
	active bool
}

func parseBrowserID(text string) string {
	for line := range strings.Lines(text) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "browserId: "); ok {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

// parseTabsContext returns the active Monarch tab, else the first Monarch tab.
func parseTabsContext(text string) (browserTab, bool) {
	var first browserTab
	found := false
	for line := range strings.Lines(text) {
		tab, ok := parseTabListLine(line)
		if !ok || !isMonarchURL(tab.url) {
			continue
		}
		if tab.active {
			return tab, true
		}
		if !found {
			first, found = tab, true
		}
	}
	return first, found
}

func parseTabListLine(line string) (browserTab, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	candidate, active := strings.CutPrefix(trimmed, "*")
	rest, ok := strings.CutPrefix(strings.TrimLeft(candidate, " \t"), "[")
	if !ok {
		return browserTab{}, false
	}
	idText, rest, ok := strings.Cut(rest, "]")
	if !ok {
		return browserTab{}, false
	}
	id, err := strconv.ParseUint(idText, 10, 64)
	if err != nil {
		return browserTab{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return browserTab{}, false
	}
	return browserTab{id: id, url: fields[0], active: active}, true
}

func isMonarchURL(url string) bool {
	return strings.HasPrefix(url, monarchAppPrefix)
}
