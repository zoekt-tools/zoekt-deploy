package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var probeHTTP = &http.Client{
	Timeout:       40 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func verify(ctx context.Context, dir string, cfg config, out outputs, repos map[string]string, phase string) error {
	account := "owner"
	switch phase {
	case "reader", "revoked":
		account = "reader"
	case "owner", "unlinked", "reduced":
	default:
		return fmt.Errorf("unknown verification phase %q", phase)
	}
	receipt := filepath.Join(dir, "verified-"+phase+".json")
	if err := os.Remove(receipt); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear previous verification result: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, account+".token"))
	if err != nil {
		return err
	}
	bearer := strings.TrimSpace(string(data))
	iap, err := readJSON[oauthFile](filepath.Join(dir, iapOAuthFile))
	if err != nil {
		return err
	}
	var proxy string
	if err := retry(ctx, func(ctx context.Context) error {
		var err error
		proxy, err = signIAPJWT(ctx, out, cfg.Project)
		return err
	}); err != nil {
		return err
	}
	if err := retry(ctx, func(ctx context.Context) error { return checkIAP(ctx, out.PublicURL, proxy, bearer, iap.Web.ClientID) }); err != nil {
		return err
	}
	if err := retry(ctx, func(ctx context.Context) error {
		client := newMCP(out.PublicURL, proxy, bearer)
		if err := client.connect(ctx); err != nil {
			return err
		}
		return checkTools(ctx, client, cfg.Org, repos, phase)
	}); err != nil {
		return err
	}
	if err := writeJSON(receipt, fields{"phase": phase, "public_url": out.PublicURL, "passed": true}); err != nil {
		return err
	}
	fmt.Println("Passed", phase)
	return nil
}

func retry(ctx context.Context, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := check(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		fmt.Println("Waiting:", err)
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

func signIAPJWT(ctx context.Context, out outputs, project string) (string, error) {
	dir, err := os.MkdirTemp("", "zoekt-iap-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	src, dst := filepath.Join(dir, "claims.json"), filepath.Join(dir, "token")
	now := time.Now()
	claims := fields{"iss": out.ProbeAccount, "sub": out.ProbeAccount, "aud": out.PublicURL + "/*", "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()}
	if err := writeJSON(src, claims); err != nil {
		return "", err
	}
	if _, err := capture(ctx, "gcloud", "iam", "service-accounts", "sign-jwt", "--iam-account="+out.ProbeAccount, "--project="+project, "--quiet", src, dst); err != nil {
		return "", fmt.Errorf("sign the IAP probe JWT: %w", err)
	}
	data, err := os.ReadFile(dst)
	return strings.TrimSpace(string(data)), err
}

type mcpClient struct {
	origin  string
	headers http.Header
	seq     int
}

func newMCP(origin, proxy, bearer string) *mcpClient {
	c := &mcpClient{origin: origin, headers: make(http.Header)}
	if proxy != "" {
		c.headers.Set("Proxy-Authorization", "Bearer "+proxy)
	}
	if bearer != "" {
		c.headers.Set("Authorization", "Bearer "+bearer)
	}
	return c
}

func (c *mcpClient) request(ctx context.Context, path string, message fields) (*http.Response, error) {
	method := http.MethodGet
	var body io.Reader
	if message != nil {
		data, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return nil, err
	}
	req.Header = c.headers.Clone()
	if body != nil {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
	}
	return probeHTTP.Do(req)
}

func checkIAP(ctx context.Context, origin, proxy, bearer, clientID string) error {
	for _, probe := range []struct {
		client  *mcpClient
		path    string
		body    fields
		check   func(*http.Response) bool
		failure string
	}{
		{newMCP(origin, "", bearer), "/link", nil, func(r *http.Response) bool { return slices.Contains([]int{302, 401, 403}, r.StatusCode) }, "IAP admitted a request with only an MCP token"},
		{newMCP(origin, "", ""), "/link", nil, func(r *http.Response) bool {
			loc, err := url.Parse(r.Header.Get("Location"))
			return err == nil && r.StatusCode == http.StatusFound && loc.Hostname() == "accounts.google.com" &&
				loc.Query().Get("client_id") == clientID && loc.Query().Get("redirect_uri") == iapCallback(clientID)
		}, "IAP did not use the configured OAuth client and redirect URI"},
		{newMCP(origin, proxy, ""), "/readyz", nil, func(r *http.Response) bool { return r.StatusCode == http.StatusOK }, "IAP or the Cloud Run service is not ready"},
		{newMCP(origin, proxy, ""), "/mcp", fields{}, func(r *http.Response) bool {
			return r.StatusCode == http.StatusUnauthorized && r.Header.Get("WWW-Authenticate") != ""
		}, "the MCP server did not challenge an absent bearer token"},
	} {
		resp, err := probe.client.request(ctx, probe.path, probe.body)
		if err != nil {
			return err
		}
		ok := probe.check(resp)
		resp.Body.Close()
		if !ok {
			return fmt.Errorf("%s (HTTP %d)", probe.failure, resp.StatusCode)
		}
	}
	return nil
}

type rpcReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (c *mcpClient) rpc(ctx context.Context, method string, params fields, dst any) error {
	c.seq++
	request := fields{"jsonrpc": "2.0", "method": method}
	if params != nil {
		request["params"] = params
	}
	if dst != nil {
		request["id"] = c.seq
	}
	res, err := c.request(ctx, "/mcp", request)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return errors.New("MCP returned HTTP 401; renew the Google login token")
	}
	if !slices.Contains([]int{200, 202, 204}, res.StatusCode) {
		return fmt.Errorf("%s returned HTTP %d", method, res.StatusCode)
	}
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		c.headers.Set("Mcp-Session-Id", id)
	}
	if dst == nil {
		return nil
	}
	var reply rpcReply
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if media == "text/event-stream" {
		reply, err = readSSE(res.Body, c.seq)
	} else {
		err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&reply)
	}
	if err != nil {
		return err
	}
	if reply.ID != c.seq || len(reply.Error) != 0 {
		return fmt.Errorf("%s returned an unexpected JSON-RPC reply", method)
	}
	return json.Unmarshal(reply.Result, dst)
}

func readSSE(stream io.Reader, id int) (rpcReply, error) {
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var event bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if event.Len()+len(data) > 4<<20 {
				return rpcReply{}, errors.New("MCP event exceeds the size limit")
			}
			event.Write(bytes.TrimPrefix(data, []byte(" ")))
			event.WriteByte('\n')
		}
		if len(line) == 0 && event.Len() != 0 {
			var reply rpcReply
			if err := json.Unmarshal(event.Bytes(), &reply); err != nil {
				return reply, err
			}
			if reply.ID == id {
				return reply, nil
			}
			event.Reset()
		}
	}
	if err := scanner.Err(); err != nil {
		return rpcReply{}, err
	}
	return rpcReply{}, errors.New("the MCP stream did not return a response")
}

func (c *mcpClient) connect(ctx context.Context) error {
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.rpc(ctx, "initialize", fields{"protocolVersion": "2025-06-18", "capabilities": fields{}, "clientInfo": fields{"name": "zoekt-deploy-e2e", "version": "1"}}, &init); err != nil {
		return err
	}
	c.headers.Set("MCP-Protocol-Version", init.ProtocolVersion)
	if err := c.rpc(ctx, "notifications/initialized", nil, nil); err != nil {
		return err
	}
	var result struct{ Tools []struct{ Name string } }
	if err := c.rpc(ctx, "tools/list", nil, &result); err != nil {
		return err
	}
	for _, name := range []string{"keyword_search", "list_repos", "read_file", "list_files"} {
		if !slices.ContainsFunc(result.Tools, func(t struct{ Name string }) bool { return t.Name == name }) {
			return fmt.Errorf("missing MCP tool %s", name)
		}
	}
	return nil
}

type toolAnswer struct {
	text   string
	failed bool
}

type toolCaller interface {
	call(context.Context, string, fields) (toolAnswer, error)
}

func (c *mcpClient) call(ctx context.Context, name string, args fields) (toolAnswer, error) {
	var result struct {
		IsError bool
		Content []struct{ Type, Text string }
	}
	if err := c.rpc(ctx, "tools/call", fields{"name": name, "arguments": args}, &result); err != nil {
		return toolAnswer{}, err
	}
	var text []string
	for _, block := range result.Content {
		if block.Type == "text" {
			text = append(text, block.Text)
		}
	}
	return toolAnswer{strings.Join(text, "\n"), result.IsError}, nil
}

func checkTools(ctx context.Context, c *mcpClient, org string, repos map[string]string, phase string) error {
	visible := map[string][]string{"owner": roles, "reader": {"shared"}, "reduced": {"shared", "private"}}[phase]
	list, err := c.call(ctx, "list_repos", fields{"query": org})
	if err != nil {
		return err
	}
	if list.failed {
		return errors.New("list_repos returned a tool error")
	}
	prefix := "github.com/" + org + "/"
	var found []string
	for _, role := range roles {
		if strings.Contains(list.text, prefix+repos[role]) {
			found = append(found, role)
		}
	}
	if !slices.Equal(found, visible) {
		return fmt.Errorf("visible fixtures: got %v, want %v", found, visible)
	}
	if phase == "unlinked" {
		if !strings.Contains(list.text, c.origin+"/link") {
			return errors.New("the server did not give the link URL")
		}
		return nil
	}
	if phase == "revoked" && !strings.Contains(list.text, "can read none of the indexed repositories") {
		return errors.New("the server did not report the revoked access")
	}
	for _, role := range roles {
		repo := prefix + repos[role]
		marker := "ZOEKTFIXTURE_" + strings.ToUpper(role)
		result, err := c.call(ctx, "keyword_search", fields{"query": marker})
		if err != nil {
			return err
		}
		if !slices.Contains(visible, role) {
			if result.failed || strings.Contains(result.text, marker) || strings.Contains(result.text, repo) {
				return fmt.Errorf("search returned the %s fixture", role)
			}
			if phase == "reader" {
				if err := checkHidden(ctx, c, repo, prefix+"missing-fixture", role); err != nil {
					return err
				}
			}
			continue
		}
		if result.failed || !strings.Contains(result.text, marker) || !strings.Contains(result.text, repo) {
			return fmt.Errorf("search lost the %s fixture", role)
		}
		data, err := c.call(ctx, "read_file", fields{"repo": repo, "path": "fixture.go"})
		if err != nil {
			return err
		}
		if data.failed || !strings.Contains(data.text, marker) {
			return fmt.Errorf("read_file lost the %s fixture", role)
		}
		files, err := c.call(ctx, "list_files", fields{"repo": repo})
		if err != nil {
			return err
		}
		if files.failed || !strings.Contains(files.text, "fixture.go") {
			return fmt.Errorf("list_files lost the %s fixture", role)
		}
		if phase == "reader" {
			if err := checkSymbol(ctx, c, repo, role, true); err != nil {
				return err
			}
		}
	}
	fmt.Println("Visible fixtures:", strings.Join(found, ", "))
	return nil
}

func checkHidden(ctx context.Context, c toolCaller, hidden, missing, role string) error {
	for _, name := range []string{"read_file", "list_files"} {
		for _, revision := range []string{"", "HEAD"} {
			args := fields{"repo": missing}
			if revision != "" {
				args["revision"] = revision
			}
			if name == "read_file" {
				args["path"] = "fixture.go"
			}
			expected, err := c.call(ctx, name, args)
			if err != nil {
				return err
			}
			args["repo"] = hidden
			actual, err := c.call(ctx, name, args)
			if err != nil {
				return err
			}
			expected.text = strings.ReplaceAll(expected.text, missing, hidden)
			if expected != actual {
				return fmt.Errorf("%s revealed the %s fixture", name, role)
			}
		}
	}
	return checkSymbol(ctx, c, hidden, role, false)
}

func checkSymbol(ctx context.Context, c toolCaller, repo, role string, visible bool) error {
	symbol := fixtureSymbol(role)
	text, err := c.call(ctx, "keyword_search", fields{"query": "repo:^" + regexp.QuoteMeta(repo) + "$ rev:HEAD type:symbol " + symbol})
	if err != nil {
		return err
	}
	if text.failed || strings.Contains(text.text, symbol) != visible || !visible && strings.Contains(text.text, "fixture.go") {
		return fmt.Errorf("unexpected symbol result for the %s fixture", role)
	}
	return nil
}
