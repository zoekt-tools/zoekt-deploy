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

const (
	probeTimeout   = 40 * time.Second
	retryTimeout   = 95 * time.Second
	retryInterval  = 5 * time.Second
	jwtLifetime    = 10 * time.Minute
	maxMCPBytes    = 4 << 20
	scannerBufSize = 4096

	toolSearch    = "keyword_search"
	toolListRepos = "list_repos"
	toolReadFile  = "read_file"
	toolListFiles = "list_files"
	argRepo       = "repo"
	argQuery      = "query"
	fixtureFile   = "fixture.go"
)

func probeClient() *http.Client {
	return &http.Client{
		Timeout:       probeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func verifyAccount(phase string) (string, error) {
	switch phase {
	case accountReader, phaseRevoked:
		return accountReader, nil
	case accountOwner, phaseUnlinked, phaseReduced:
		return accountOwner, nil
	default:
		return "", fmt.Errorf("%w: unknown verification phase %q", errUsage, phase)
	}
}

func probeStack(
	ctx context.Context, cfg config, out outputs, bearer, iapClientID string, repos map[string]string, phase string,
) error {
	var proxy string

	err := retry(ctx, func(ctx context.Context) error {
		var err error

		proxy, err = signIAPJWT(ctx, out, cfg.Project)

		return err
	})
	if err != nil {
		return err
	}

	err = retry(ctx, func(ctx context.Context) error {
		return checkIAP(ctx, out.PublicURL, proxy, bearer, iapClientID)
	})
	if err != nil {
		return err
	}

	return retry(ctx, func(ctx context.Context) error {
		client := newMCP(out.PublicURL, proxy, bearer)

		err := client.connect(ctx)
		if err != nil {
			return err
		}

		return checkTools(ctx, client, cfg.Org, repos, phase)
	})
}

func verify(ctx context.Context, dir string, cfg config, out outputs, repos map[string]string, phase string) error {
	account, err := verifyAccount(phase)
	if err != nil {
		return err
	}

	receipt := filepath.Join(dir, "verified-"+phase+".json")

	err = os.Remove(receipt)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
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

	err = probeStack(ctx, cfg, out, bearer, iap.Web.ClientID, repos, phase)
	if err != nil {
		return err
	}

	err = writeJSON(receipt, fields{"phase": phase, "public_url": out.PublicURL, "passed": true})
	if err != nil {
		return err
	}

	fmt.Println("Passed", phase)

	return nil
}

func retry(ctx context.Context, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, retryTimeout)
	defer cancel()

	for {
		err := ctx.Err()
		if err != nil {
			return fmt.Errorf("retry stopped: %w", err)
		}

		err = check(ctx)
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
		case <-time.After(retryInterval):
		}
	}
}

func signIAPJWT(ctx context.Context, out outputs, project string) (string, error) {
	dir, err := os.MkdirTemp("", "zoekt-iap-")
	if err != nil {
		return "", err
	}

	defer func() { _ = os.RemoveAll(dir) }()

	src, dst := filepath.Join(dir, "claims.json"), filepath.Join(dir, "token")
	now := time.Now()

	claims := fields{
		"iss": out.ProbeAccount, "sub": out.ProbeAccount, "aud": out.PublicURL + "/*",
		"iat": now.Unix(), "exp": now.Add(jwtLifetime).Unix(),
	}

	err = writeJSON(src, claims)
	if err != nil {
		return "", err
	}

	_, err = capture(ctx, "gcloud", "iam", "service-accounts", "sign-jwt",
		"--iam-account="+out.ProbeAccount, "--project="+project, "--quiet", src, dst)
	if err != nil {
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
	client := &mcpClient{origin: origin, headers: make(http.Header)}
	if proxy != "" {
		client.headers.Set("Proxy-Authorization", "Bearer "+proxy)
	}

	if bearer != "" {
		client.headers.Set("Authorization", "Bearer "+bearer)
	}

	return client
}

func (c *mcpClient) request(ctx context.Context, path string, message fields) (*http.Response, error) {
	method := http.MethodGet

	var body io.Reader

	if message != nil {
		data, err := json.Marshal(message)
		if err != nil {
			return nil, fmt.Errorf("encode the MCP request: %w", err)
		}

		body = bytes.NewReader(data)
		method = http.MethodPost
	}

	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return nil, fmt.Errorf("build the MCP request: %w", err)
	}

	req.Header = c.headers.Clone()
	if body != nil {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := probeClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("send the MCP request: %w", err)
	}

	return res, nil
}

type iapProbe struct {
	client  *mcpClient
	path    string
	body    fields
	check   func(*http.Response) bool
	failure string
}

func iapProbes(origin, proxy, bearer, clientID string) []iapProbe {
	return []iapProbe{
		{
			newMCP(origin, "", bearer), "/link", nil,
			func(r *http.Response) bool { return slices.Contains([]int{302, 401, 403}, r.StatusCode) },
			"IAP admitted a request with only an MCP token",
		},
		{
			newMCP(origin, "", ""), "/link", nil,
			func(r *http.Response) bool {
				loc, err := url.Parse(r.Header.Get("Location"))

				return err == nil && r.StatusCode == http.StatusFound && loc.Hostname() == "accounts.google.com" &&
					loc.Query().Get("client_id") == clientID && loc.Query().Get("redirect_uri") == iapCallback(clientID)
			},
			"IAP did not use the configured OAuth client and redirect URI",
		},
		{
			newMCP(origin, proxy, ""), "/readyz", nil,
			func(r *http.Response) bool { return r.StatusCode == http.StatusOK },
			"IAP or the Cloud Run service is not ready",
		},
		{
			newMCP(origin, proxy, ""), "/mcp",
			fields{},
			func(r *http.Response) bool {
				return r.StatusCode == http.StatusUnauthorized && r.Header.Get("WWW-Authenticate") != ""
			},
			"the MCP server did not challenge an absent bearer token",
		},
	}
}

func checkIAP(ctx context.Context, origin, proxy, bearer, clientID string) error {
	for _, probe := range iapProbes(origin, proxy, bearer, clientID) {
		resp, err := probe.client.request(ctx, probe.path, probe.body)
		if err != nil {
			return err
		}

		ok := probe.check(resp)
		_ = resp.Body.Close()

		if !ok {
			return fmt.Errorf("%w: %s (HTTP %d)", errCheckFailed, probe.failure, resp.StatusCode)
		}
	}

	return nil
}

type rpcReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func checkRPCStatus(method string, res *http.Response) error {
	if res.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: MCP returned HTTP 401; renew the Google login token", errUnexpectedResponse)
	}

	if !slices.Contains([]int{http.StatusOK, http.StatusAccepted, http.StatusNoContent}, res.StatusCode) {
		return fmt.Errorf("%w: %s returned HTTP %d", errUnexpectedResponse, method, res.StatusCode)
	}

	return nil
}

func (c *mcpClient) decodeReply(res *http.Response) (rpcReply, error) {
	var reply rpcReply

	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if media == "text/event-stream" {
		return readSSE(res.Body, c.seq)
	}

	err := json.NewDecoder(io.LimitReader(res.Body, maxMCPBytes)).Decode(&reply)
	if err != nil {
		return reply, fmt.Errorf("decode the MCP reply: %w", err)
	}

	return reply, nil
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

	defer func() { _ = res.Body.Close() }()

	err = checkRPCStatus(method, res)
	if err != nil {
		return err
	}

	if session := res.Header.Get("Mcp-Session-Id"); session != "" {
		c.headers.Set("Mcp-Session-Id", session)
	}

	if dst == nil {
		return nil
	}

	reply, err := c.decodeReply(res)
	if err != nil {
		return err
	}

	if reply.ID != c.seq || len(reply.Error) != 0 {
		return fmt.Errorf("%w: %s returned an unexpected JSON-RPC reply", errUnexpectedResponse, method)
	}

	err = json.Unmarshal(reply.Result, dst)
	if err != nil {
		return fmt.Errorf("decode the %s result: %w", method, err)
	}

	return nil
}

func readSSE(stream io.Reader, want int) (rpcReply, error) {
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, scannerBufSize), maxMCPBytes)

	var event bytes.Buffer

	for scanner.Scan() {
		line := scanner.Bytes()
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if event.Len()+len(data) > maxMCPBytes {
				return rpcReply{}, fmt.Errorf("%w: MCP event exceeds the size limit", errUnexpectedResponse)
			}

			event.Write(bytes.TrimPrefix(data, []byte(" ")))
			event.WriteByte('\n')
		}

		if len(line) == 0 && event.Len() != 0 {
			var reply rpcReply

			err := json.Unmarshal(event.Bytes(), &reply)
			if err != nil {
				return reply, fmt.Errorf("decode the MCP event: %w", err)
			}

			if reply.ID == want {
				return reply, nil
			}

			event.Reset()
		}
	}

	err := scanner.Err()
	if err != nil {
		return rpcReply{}, fmt.Errorf("read the MCP stream: %w", err)
	}

	return rpcReply{}, fmt.Errorf("%w: the MCP stream did not return a response", errUnexpectedResponse)
}

type mcpTool struct {
	Name string `json:"name"`
}

func (c *mcpClient) connect(ctx context.Context) error {
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
	}

	initParams := fields{
		"protocolVersion": "2025-06-18", "capabilities": fields{},
		"clientInfo": fields{keyName: "zoekt-deploy-e2e", "version": "1"},
	}

	err := c.rpc(ctx, "initialize", initParams, &initialized)
	if err != nil {
		return err
	}

	c.headers.Set("Mcp-Protocol-Version", initialized.ProtocolVersion)

	err = c.rpc(ctx, "notifications/initialized", nil, nil)
	if err != nil {
		return err
	}

	var result struct {
		Tools []mcpTool `json:"tools"`
	}

	err = c.rpc(ctx, "tools/list", nil, &result)
	if err != nil {
		return err
	}

	for _, name := range []string{toolSearch, toolListRepos, toolReadFile, toolListFiles} {
		if !slices.ContainsFunc(result.Tools, func(tool mcpTool) bool { return tool.Name == name }) {
			return fmt.Errorf("%w: missing MCP tool %s", errUnexpectedResponse, name)
		}
	}

	return nil
}

type toolAnswer struct {
	text   string
	failed bool
}

type toolCaller interface {
	call(ctx context.Context, name string, args fields) (toolAnswer, error)
}

func (c *mcpClient) call(ctx context.Context, name string, args fields) (toolAnswer, error) {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}

	err := c.rpc(ctx, "tools/call", fields{keyName: name, "arguments": args}, &result)
	if err != nil {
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

func checkTools(ctx context.Context, client *mcpClient, org string, repos map[string]string, phase string) error {
	visible := map[string][]string{
		accountOwner: fixtureRoles(), accountReader: {roleShared}, phaseReduced: {roleShared, rolePrivate},
	}[phase]

	list, err := client.call(ctx, toolListRepos, fields{argQuery: org})
	if err != nil {
		return err
	}

	if list.failed {
		return fmt.Errorf("%w: list_repos returned a tool error", errCheckFailed)
	}

	prefix := "github.com/" + org + "/"

	var found []string

	for _, role := range fixtureRoles() {
		if strings.Contains(list.text, prefix+repos[role]) {
			found = append(found, role)
		}
	}

	if !slices.Equal(found, visible) {
		return fmt.Errorf("%w: visible fixtures: got %v, want %v", errCheckFailed, found, visible)
	}

	if phase == phaseUnlinked {
		if !strings.Contains(list.text, client.origin+"/link") {
			return fmt.Errorf("%w: the server did not give the link URL", errCheckFailed)
		}

		return nil
	}

	if phase == phaseRevoked && !strings.Contains(list.text, "can read none of the indexed repositories") {
		return fmt.Errorf("%w: the server did not report the revoked access", errCheckFailed)
	}

	for _, role := range fixtureRoles() {
		repo := prefix + repos[role]

		var err error
		if slices.Contains(visible, role) {
			err = checkVisibleRole(ctx, client, repo, role, phase)
		} else {
			err = checkHiddenRole(ctx, client, repo, prefix, role, phase)
		}

		if err != nil {
			return err
		}
	}

	fmt.Println("Visible fixtures:", strings.Join(found, ", "))

	return nil
}

func checkHiddenRole(ctx context.Context, client *mcpClient, repo, prefix, role, phase string) error {
	marker := "ZOEKTFIXTURE_" + strings.ToUpper(role)

	result, err := client.call(ctx, toolSearch, fields{argQuery: marker})
	if err != nil {
		return err
	}

	if result.failed || strings.Contains(result.text, marker) || strings.Contains(result.text, repo) {
		return fmt.Errorf("%w: search returned the %s fixture", errCheckFailed, role)
	}

	if phase == accountReader {
		return checkHidden(ctx, client, repo, prefix+"missing-fixture", role)
	}

	return nil
}

func checkVisibleRole(ctx context.Context, client *mcpClient, repo, role, phase string) error {
	marker := "ZOEKTFIXTURE_" + strings.ToUpper(role)

	result, err := client.call(ctx, toolSearch, fields{argQuery: marker})
	if err != nil {
		return err
	}

	if result.failed || !strings.Contains(result.text, marker) || !strings.Contains(result.text, repo) {
		return fmt.Errorf("%w: search lost the %s fixture", errCheckFailed, role)
	}

	data, err := client.call(ctx, toolReadFile, fields{argRepo: repo, "path": fixtureFile})
	if err != nil {
		return err
	}

	if data.failed || !strings.Contains(data.text, marker) {
		return fmt.Errorf("%w: read_file lost the %s fixture", errCheckFailed, role)
	}

	files, err := client.call(ctx, toolListFiles, fields{argRepo: repo})
	if err != nil {
		return err
	}

	if files.failed || !strings.Contains(files.text, fixtureFile) {
		return fmt.Errorf("%w: list_files lost the %s fixture", errCheckFailed, role)
	}

	if phase == accountReader {
		return checkSymbol(ctx, client, repo, role, true)
	}

	return nil
}

func checkHidden(ctx context.Context, client toolCaller, hidden, missing, role string) error {
	for _, name := range []string{toolReadFile, toolListFiles} {
		for _, revision := range []string{"", "HEAD"} {
			args := fields{argRepo: missing}
			if revision != "" {
				args["revision"] = revision
			}

			if name == toolReadFile {
				args["path"] = fixtureFile
			}

			expected, err := client.call(ctx, name, args)
			if err != nil {
				return err
			}

			args[argRepo] = hidden

			actual, err := client.call(ctx, name, args)
			if err != nil {
				return err
			}

			expected.text = strings.ReplaceAll(expected.text, missing, hidden)
			if expected != actual {
				return fmt.Errorf("%w: %s revealed the %s fixture", errCheckFailed, name, role)
			}
		}
	}

	return checkSymbol(ctx, client, hidden, role, false)
}

func checkSymbol(ctx context.Context, client toolCaller, repo, role string, visible bool) error {
	symbol := fixtureSymbol(role)

	text, err := client.call(ctx, toolSearch,
		fields{argQuery: "repo:^" + regexp.QuoteMeta(repo) + "$ rev:HEAD type:symbol " + symbol})
	if err != nil {
		return err
	}

	if text.failed || strings.Contains(text.text, symbol) != visible ||
		!visible && strings.Contains(text.text, fixtureFile) {
		return fmt.Errorf("%w: unexpected symbol result for the %s fixture", errCheckFailed, role)
	}

	return nil
}
