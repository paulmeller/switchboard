package cloud

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	apiTimeout = 15 * time.Second
	maxAPIBody = 8 << 20
)

// errTooLarge is a response body over maxAPIBody.
var errTooLarge = errors.New("GitHub response too large")

// Response is one GitHub REST reply. Non-2xx statuses are not errors.
type Response struct {
	Status int
	ETag   string
	Body   []byte
}

// GitHub performs REST calls. path starts with "/repos/".
type GitHub interface {
	Do(ctx context.Context, method, path, etag string, body []byte) (Response, error)
}

// HTTPGitHub calls the REST API directly with a token.
type HTTPGitHub struct {
	BaseURL string // default https://api.github.com
	Token   string
}

// Do implements GitHub.
func (g HTTPGitHub) Do(ctx context.Context, method, path, etag string, body []byte) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	var in io.Reader
	if body != nil {
		in = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, in)
	if err != nil {
		return Response{}, errors.New("invalid GitHub request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "switchboard")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Response{}, errors.New("GitHub request failed")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody+1))
	if err != nil {
		return Response{}, errors.New("GitHub response unreadable")
	}
	if len(data) > maxAPIBody {
		return Response{}, errTooLarge
	}
	return Response{Status: resp.StatusCode, ETag: resp.Header.Get("ETag"), Body: data}, nil
}

// CLIGitHub calls the REST API through the genuine gh CLI, which keeps the
// sign-in. Request bodies travel on stdin, never in argv.
type CLIGitHub struct {
	Path string
	Env  []string
}

// Do implements GitHub.
func (g CLIGitHub) Do(ctx context.Context, method, path, etag string, body []byte) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	args := []string{"api", "-i", "--hostname", "github.com", "--method", method, strings.TrimPrefix(path, "/")}
	if etag != "" {
		args = append(args, "-H", "If-None-Match: "+etag)
	}
	if body != nil {
		args = append(args, "--input", "-")
	}
	cmd := exec.CommandContext(ctx, g.Path, args...)
	cmd.Env, cmd.WaitDelay = g.Env, time.Second
	if body != nil {
		cmd.Stdin = bytes.NewReader(body)
	}
	out := &capped{max: maxAPIBody}
	cmd.Stdout = out
	// gh exits non-zero for 304 and errors but still prints the response, so the
	// status line decides. stderr is discarded.
	runErr := cmd.Run()
	resp, ok := parseInclude(out.Bytes())
	if !ok || out.over || ctx.Err() != nil {
		if runErr != nil {
			return Response{}, errors.New("gh api failed; check gh auth status or set GH_TOKEN")
		}
		return Response{}, errors.New("unexpected gh api output")
	}
	return resp, nil
}

// parseInclude reads "gh api -i" output: status line, headers, blank line, body.
func parseInclude(out []byte) (Response, bool) {
	head, body, ok := bytes.Cut(out, []byte("\r\n\r\n"))
	if alt, rest, found := bytes.Cut(out, []byte("\n\n")); found && (!ok || len(alt) < len(head)) {
		head, body, ok = alt, rest, true
	}
	if !ok {
		head, body = out, nil
	}
	lines := strings.Split(strings.ReplaceAll(string(head), "\r", ""), "\n")
	fields := strings.Fields(lines[0])
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return Response{}, false
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return Response{}, false
	}
	resp := Response{Status: status, Body: body}
	for _, line := range lines[1:] {
		if k, v, found := strings.Cut(line, ":"); found && textproto.CanonicalMIMEHeaderKey(k) == "Etag" {
			resp.ETag = strings.TrimSpace(v)
		}
	}
	return resp, true
}

// capped keeps at most max bytes and remembers that more arrived.
type capped struct {
	bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); len(p) > room {
		c.over = true
		c.Buffer.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return c.Buffer.Write(p)
}
