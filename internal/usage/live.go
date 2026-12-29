package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"switchboard/internal/provider"
	"switchboard/internal/state"
)

// Operation is a closed read-only allowlist, separate from task execution.
type Operation uint8

const (
	CodexLimits Operation = iota
	ClaudeLogin
	GrokBilling
	AgyUsage
	ClaudeUsage
	CodexModels
	GrokModels
	AgyModels
)

type Runner interface {
	Read(context.Context, Operation, []string) ([]byte, error)
}

// Commands runs the genuine CLIs. Home is the user's home, used to find a grok
// that is not on PATH.
type Commands struct{ Home string }

func (c Commands) Read(ctx context.Context, op Operation, env []string) ([]byte, error) {
	var name string
	var args []string
	switch op {
	case CodexLimits, CodexModels:
		name, args = "codex", []string{"-s", "read-only", "app-server"}
	case ClaudeLogin:
		name, args = "claude", []string{"auth", "status", "--json"}
	case AgyModels:
		name, args = "agy", []string{"models"}
	case GrokBilling, GrokModels:
		// --no-leader: never connect to, or start, Grok's background service.
		name, args = "grok", []string{"agent", "--no-leader", "stdio"}
	case AgyUsage:
		// Print-mode slash-command expansion of the built-in /usage; never free text.
		name, args = "agy", []string{"--output-format", "json", "--print", "/usage"}
	case ClaudeUsage:
		// Built-in /usage handled locally by the CLI; never free text, never --bare.
		name, args = "claude", []string{"-p", "/usage", "--output-format", "json"}
	default:
		return nil, errors.New("unsupported operation")
	}
	if op == GrokBilling || op == GrokModels {
		path, err := provider.LookTool(name, c.Home, env)
		if err != nil {
			return nil, err
		}
		name = path
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 100 * time.Millisecond
	if op == GrokBilling || op == GrokModels {
		cmd.Env = append(append([]string{}, env...), "GROK_DISABLE_AUTOUPDATER=1")
	}
	if op == ClaudeUsage || op == GrokBilling || op == GrokModels {
		// Never load a project's hooks or settings.
		cmd.Dir = "/"
	}
	if op != CodexLimits && op != CodexModels && op != GrokBilling && op != GrokModels {
		var out bounded
		cmd.Stdout = &out
		err := cmd.Run()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var exitErr *exec.ExitError
		if err != nil && op == ClaudeLogin && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// Claude reports signed-out status with exit 1 and structured JSON.
			if loggedIn, parseErr := claudeLogin(out.data); parseErr == nil && !*loggedIn {
				err = nil
			}
		}
		if err != nil || out.overflow {
			return nil, errors.New("usage command failed")
		}
		return out.data, nil
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	// Always reap the child, including malformed RPC and early EOF paths.
	defer func() {
		_ = stdin.Close()
		stop := time.AfterFunc(100*time.Millisecond, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		stop.Stop()
	}()
	rpc := rateRPC
	switch op {
	case CodexModels:
		rpc = modelsRPC
	case GrokBilling:
		rpc = billingRPC
	case GrokModels:
		rpc = initializeRPC
	}
	result, err := rpc(stdout, stdin)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return result, err
}

type bounded struct {
	data     []byte
	overflow bool
}

func (b *bounded) Write(p []byte) (int, error) {
	n := len(p)
	left := 65536 - len(b.data)
	if n > left {
		b.overflow = true
		p = p[:left]
	}
	b.data = append(b.data, p...)
	return n, nil
}

// billingRPC writes exactly two requests: initialize and the billing extension
// (extension methods carry a "_" prefix on the wire). No session or prompt
// exists. Notifications in between are discarded unread.
func billingRPC(reader io.Reader, writer io.Writer) ([]byte, error) {
	return grokRPC(reader, writer, "_x.ai/billing")
}

// initializeRPC returns the initialize result, which names Grok's models.
func initializeRPC(reader io.Reader, writer io.Writer) ([]byte, error) {
	return grokRPC(reader, writer, "")
}

func grokRPC(reader io.Reader, writer io.Writer, second string) ([]byte, error) {
	enc := json.NewEncoder(writer)
	send := func(id int, method string, params any) error {
		return enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	}
	if err := send(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(io.LimitReader(reader, maxBillingBytes))
	scanner.Buffer(make([]byte, 4096), maxBillingBytes)
	want := 1
	for scanner.Scan() {
		var msg struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method != "" || msg.ID != want {
			continue
		}
		if len(msg.Error) > 0 && string(msg.Error) != "null" || len(msg.Result) == 0 || string(msg.Result) == "null" {
			return nil, errors.New("RPC operation failed")
		}
		if want == 2 || second == "" {
			return msg.Result, nil
		}
		want = 2
		if err := send(2, second, map[string]any{}); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("incomplete RPC response")
}

// maxBillingBytes bounds the whole Grok exchange; its initialize reply and
// startup notifications are far larger than Codex's.
const maxBillingBytes = 4 << 20

// rateRPC writes exactly three protocol messages. No thread, turn or prompt exists.
func rateRPC(reader io.Reader, writer io.Writer) ([]byte, error) {
	return codexRPC(reader, writer, "account/rateLimits/read", nil)
}

// modelsRPC lists models the same way, hidden ones included so that they are
// never mistaken for unsupported.
func modelsRPC(reader io.Reader, writer io.Writer) ([]byte, error) {
	return codexRPC(reader, writer, "model/list", map[string]any{"includeHidden": true, "limit": 200})
}

func codexRPC(reader io.Reader, writer io.Writer, method string, params any) ([]byte, error) {
	enc := json.NewEncoder(writer)
	if err := enc.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]string{"name": "switchboard", "version": "0.1.0"}}}); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(io.LimitReader(reader, 262145))
	scanner.Buffer(make([]byte, 4096), 65536)
	consumed := 0
	for scanner.Scan() {
		consumed += len(scanner.Bytes()) + 1
		if consumed > 262144 {
			break
		}
		var msg struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			return nil, errors.New("invalid RPC response")
		}
		if msg.ID != 1 && msg.ID != 2 {
			continue
		}
		if len(msg.Error) > 0 && string(msg.Error) != "null" {
			return nil, errors.New("RPC operation failed")
		}
		if len(msg.Result) == 0 || string(msg.Result) == "null" {
			return nil, errors.New("missing RPC result")
		}
		if msg.ID == 1 {
			if err := enc.Encode(map[string]any{"method": "initialized"}); err != nil {
				return nil, err
			}
			if err := enc.Encode(map[string]any{"id": 2, "method": method, "params": params}); err != nil {
				return nil, err
			}
			// Only the next response for id 2 is accepted; duplicate initialization fails.
			return readRateResult(scanner)
		}
		return nil, errors.New("unexpected RPC response")
	}
	return nil, errors.New("incomplete RPC response")
}

func readRateResult(scanner *bufio.Scanner) ([]byte, error) {
	total := 0
	for scanner.Scan() {
		total += len(scanner.Bytes()) + 1
		if total > 196608 {
			break
		}
		var msg struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			break
		}
		if msg.ID == 0 {
			continue
		}
		if msg.ID != 2 || (len(msg.Error) > 0 && string(msg.Error) != "null") || len(msg.Result) == 0 || string(msg.Result) == "null" {
			break
		}
		return msg.Result, nil
	}
	return nil, errors.New("invalid rate-limit response")
}

type Codex struct {
	Runner   Runner
	Home     string
	Env      []string
	Registry provider.Registry
}

func (s Codex) Read(ctx context.Context, _, profile string) (Data, error) {
	spec := s.Registry.Spec(provider.Account{Tool: "codex", Profile: profile})
	env, err := provider.Env(spec, s.Home, withoutClaudeCredentials(s.Env))
	if err != nil {
		return Data{}, err
	}
	raw, err := s.Runner.Read(ctx, CodexLimits, env)
	if err != nil {
		return Data{}, err
	}
	var payload struct {
		Allowed *bool `json:"ordinaryUsageAllowed"`
		Limits  *struct {
			Primary   *window `json:"primary"`
			Secondary *window `json:"secondary"`
			Credits   *struct {
				Has       bool `json:"hasCredits"`
				Unlimited bool `json:"unlimited"`
			} `json:"credits"`
			Reached *string `json:"rateLimitReachedType"`
			Spend   *bool   `json:"spendControlReached"`
		} `json:"rateLimits"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Limits == nil {
		return Data{}, errors.New("invalid rate limits")
	}
	yes := true
	d := Data{ObservedAt: time.Now(), LoginOK: &yes, Source: "live codex account/rateLimits/read", Extra: map[string]any{}}
	for _, w := range []*window{payload.Limits.Primary, payload.Limits.Secondary} {
		if w == nil {
			continue
		}
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.Minutes <= 0 {
			return Data{}, errors.New("invalid window")
		}
		var reset *string
		if w.Reset != nil {
			if *w.Reset < 0 || *w.Reset > 253402300799 {
				return Data{}, errors.New("invalid reset")
			}
			v := sydneyTime(time.Unix(*w.Reset, 0))
			reset = &v
		}
		switch w.Minutes {
		case 300:
			d.Five, d.FiveReset = w.Used, reset
		case 10080:
			d.Weekly, d.WeeklyReset = w.Used, reset
		default:
			bucket := map[string]any{"used_pct": *w.Used}
			if reset != nil {
				bucket["resets_at"] = *reset
			}
			d.Extra[strconv.Itoa(w.Minutes)+"_minute"] = bucket
		}
	}
	reached := ""
	if payload.Limits.Reached != nil {
		reached = *payload.Limits.Reached
	}
	credits := payload.Limits.Credits != nil && (payload.Limits.Credits.Has || payload.Limits.Credits.Unlimited)
	full := (d.Five != nil && *d.Five >= 100) || (d.Weekly != nil && *d.Weekly >= 100)
	// Only the app-server's fixed labels are read; unknown ones are ignored.
	switch {
	case reached == "workspace_owner_credits_depleted" || reached == "workspace_member_credits_depleted" || (payload.Limits.Spend != nil && *payload.Limits.Spend):
		d.Blocked = BlockedCredits
	case credits: // purchased credits keep working past the included windows
	case reached == "workspace_owner_usage_limit_reached" || reached == "workspace_member_usage_limit_reached":
		d.Blocked = BlockedUsage
	case reached == "rate_limit_reached":
		d.Blocked = BlockedRate
	case payload.Allowed != nil && !*payload.Allowed:
		d.Blocked = BlockedCredits
		if full {
			d.Blocked = BlockedUsage
		}
	}
	return d, nil
}

type window struct {
	Used    *float64 `json:"usedPercent"`
	Minutes int      `json:"windowDurationMins"`
	Reset   *int64   `json:"resetsAt"`
}

type Claude struct {
	Registry    provider.Registry
	Runner      Runner
	Home        string
	Env         []string
	SnapshotDir string
	// CacheDir and CacheTTL cache live /usage results; ReadOnly never writes.
	CacheDir string
	CacheTTL time.Duration
	ReadOnly bool
}

func (Claude) Timeout(string) time.Duration { return ClaudeTimeout }

func (s Claude) Read(ctx context.Context, _, profile string) (Data, error) {
	dir := filepath.Join(s.Home, ".local", "share", "claude-usage", profile)
	spec := s.Registry.Spec(provider.Account{Tool: "claude", Profile: profile})
	if spec.ConfigDir != "" {
		dir = provider.ClaudeDir(spec, s.Home)
	}
	var snap Data
	var hasSnap bool
	if s.SnapshotDir != "" {
		if got, snapErr := (Snapshot{Dir: s.SnapshotDir}).Read(ctx, "claude", profile); snapErr == nil && valid(got, time.Now()) && (got.Weekly != nil || got.Five != nil) {
			snap, hasSnap = got, true
		}
	}
	// Usage reads the account's sign-in directory, also for accounts that launch
	// with a token, so map it as a config_dir account.
	signedIn := spec
	signedIn.ConfigDir = dir
	env, err := provider.Env(signedIn, s.Home, s.Env)
	if err != nil {
		return Data{}, err
	}
	notice := "quota unavailable; set config_dir for live Claude /usage"
	var failure error
	switch {
	case spec.ConfigDir != "" || profile == "work" || profile == "personal":
		d, err := s.live(ctx, profile, dir, env)
		if err == nil {
			return d, nil
		}
		failure, notice = err, err.Error()
	}
	fallback := func(login *bool) Data {
		d := snapshotData(snap)
		if login != nil && *login {
			d.LoginOK = login
		}
		if failure != nil {
			d.Notice = failure.Error() + "; using statusline snapshot"
		}
		return d
	}
	var loggedIn *bool
	raw, err := s.Runner.Read(ctx, ClaudeLogin, env)
	if err == nil {
		loggedIn, err = claudeLogin(raw)
	}
	if hasSnap {
		return fallback(loggedIn), nil
	}
	if err != nil {
		if failure != nil {
			return Data{}, failure
		}
		return Data{}, err
	}
	return Data{ObservedAt: time.Now(), LoginOK: loggedIn, Source: "live claude auth status (isolated config)", Notice: notice}, nil
}

func snapshotData(snap Data) Data {
	age := int64(time.Since(snap.ObservedAt).Seconds())
	if age < 0 {
		age = 0
	}
	yes := true
	login := snap.LoginOK
	if login == nil {
		login = &yes
	}
	return Data{
		ObservedAt:  snap.ObservedAt,
		LoginOK:     login,
		Weekly:      snap.Weekly,
		WeeklyReset: snap.WeeklyReset,
		Five:        snap.Five,
		FiveReset:   snap.FiveReset,
		Source:      "claude statusline snapshot",
		Extra: map[string]any{
			"observed_at": sydneyTime(snap.ObservedAt),
			"age_seconds": age,
		},
	}
}

func claudeLogin(raw []byte) (*bool, error) {
	var v struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(raw, &v) != nil || v.LoggedIn == nil {
		return nil, errors.New("invalid login response")
	}
	return v.LoggedIn, nil
}

// withoutClaudeCredentials keeps Claude secrets out of another tool's usage
// probe. It only removes; the tool's variables come from provider.Env.
func withoutClaudeCredentials(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(v string) bool {
		k, _, _ := strings.Cut(v, "=")
		return k == "CLAUDE_CODE_OAUTH_TOKEN" || k == "ANTHROPIC_API_KEY" || k == "CLAUDE_OAUTH_TOKEN_1" || k == "CLAUDE_OAUTH_TOKEN_2"
	})
}

var (
	errGrokUnavailable = safeError("Grok billing read failed (`grok agent stdio`); check `grok login`")
	errGrokMissing     = safeError(provider.MissingTool("grok"))
	errGrokSchema      = safeError("Grok billing reply had no usage percentage; quota unavailable")
)

const (
	grokSource       = "live grok agent stdio x.ai/billing"
	grokCachedSource = "live grok agent stdio x.ai/billing (cached)"
	// GrokTimeout bounds one Grok row: a CLI start plus one billing request.
	GrokTimeout = 15 * time.Second
)

// Grok reads the plan allowance over the CLI's own agent protocol, which needs
// no background service, session or prompt.
type Grok struct {
	Runner   Runner
	Env      []string
	Home     string
	Registry provider.Registry
	// CacheDir and CacheTTL cache successful reads; ReadOnly never writes.
	CacheDir string
	CacheTTL time.Duration
	ReadOnly bool
}

func (Grok) Timeout(string) time.Duration { return GrokTimeout }

// grokQuota is the whitelist of normalized values; also the cache format.
type grokQuota struct {
	ObservedAt time.Time `json:"observed_at"`
	Used       *float64  `json:"used_pct"`
	Period     string    `json:"period"`
	Reset      *string   `json:"resets_at"`
}

func (q grokQuota) data() Data {
	yes := true
	d := Data{ObservedAt: q.ObservedAt, LoginOK: &yes, Source: grokSource, Extra: map[string]any{"period": q.Period}}
	if q.Period == "weekly" {
		d.Weekly, d.WeeklyReset = q.Used, q.Reset
		return d
	}
	// Other periods are reported, but not passed off as a weekly window.
	d.Extra["period_used_pct"] = *q.Used
	if q.Reset != nil {
		d.Extra["period_resets_at"] = *q.Reset
	}
	return d
}

func parseGrokBilling(raw []byte, now time.Time) (grokQuota, error) {
	var reply struct {
		Config *struct {
			Used   *float64 `json:"creditUsagePercent"`
			Period *struct {
				Type string `json:"type"`
				End  string `json:"end"`
			} `json:"currentPeriod"`
		} `json:"config"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Config == nil || reply.Config.Used == nil {
		return grokQuota{}, errGrokSchema
	}
	used := *reply.Config.Used
	// Over-allowance readings are still a full window.
	if used > 100 {
		used = 100
	}
	pct, ok := validPct(&used)
	if !ok {
		return grokQuota{}, errGrokSchema
	}
	q := grokQuota{ObservedAt: now, Used: &pct, Period: "unknown"}
	if p := reply.Config.Period; p != nil {
		switch p.Type {
		case "USAGE_PERIOD_TYPE_WEEKLY":
			q.Period = "weekly"
		case "USAGE_PERIOD_TYPE_MONTHLY":
			q.Period = "monthly"
		}
		if at, err := time.Parse(time.RFC3339, p.End); err == nil {
			v := sydneyTime(at)
			q.Reset = &v
		}
	}
	return q, nil
}

func loadGrokCache(path string, ttl time.Duration, now time.Time) (Data, bool) {
	var q grokQuota
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return Data{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return Data{}, false
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil {
		return Data{}, false
	}
	age := now.Sub(q.ObservedAt)
	if _, ok := validPct(q.Used); !ok || age < 0 || age >= ttl || (q.Period != "weekly" && q.Period != "monthly" && q.Period != "unknown") {
		return Data{}, false
	}
	if q.Reset != nil {
		if _, err := time.Parse(time.RFC3339, *q.Reset); err != nil {
			return Data{}, false
		}
	}
	d := q.data()
	d.Source = grokCachedSource
	d.Extra["cache_age_seconds"] = int64(age.Seconds())
	return d, true
}

func (s Grok) Read(ctx context.Context, _, profile string) (Data, error) {
	env, err := provider.Env(s.Registry.Spec(provider.Account{Tool: "grok", Profile: profile}), s.Home, s.Env)
	if err != nil {
		return Data{}, errGrokUnavailable
	}
	now := time.Now()
	path := ""
	if s.CacheDir != "" && s.CacheTTL > 0 {
		path = filepath.Join(s.CacheDir, "grok-usage-cache-"+profile+".json")
		if d, ok := loadGrokCache(path, s.CacheTTL, now); ok {
			return d, nil
		}
	}
	raw, err := s.Runner.Read(ctx, GrokBilling, env)
	if err != nil {
		if ctx.Err() != nil {
			return Data{}, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return Data{}, errGrokMissing
		}
		return Data{}, errGrokUnavailable
	}
	q, err := parseGrokBilling(raw, now)
	if err != nil {
		return Data{}, err
	}
	if path != "" && !s.ReadOnly {
		_ = state.SaveJSON(path, q) // best effort
	}
	return q.data(), nil
}

type Unsupported struct{}

func (Unsupported) Read(context.Context, string, string) (Data, error) {
	return Data{}, errors.New("unsupported safe source")
}

// Sources dispatches independently timed sources without routing/status/classifier dependencies.
type Sources map[string]Source

func (s Sources) Read(ctx context.Context, tool, profile string) (Data, error) {
	source := s[tool]
	if source == nil {
		source = Unsupported{}
	}
	return source.Read(ctx, tool, profile)
}

func (s Sources) Timeout(tool string) time.Duration {
	if t, ok := s[tool].(Timed); ok {
		return t.Timeout(tool)
	}
	return 0
}

func lookupEnvValue(env []string, key string) string {
	for _, v := range env {
		k, x, ok := strings.Cut(v, "=")
		if ok && k == key {
			return x
		}
	}
	return ""
}

// Options are the caller's cache policy for Live sources.
type Options struct {
	// ClaudeCacheTTL caches the slow CLI reads (Claude /usage and Grok billing).
	ClaudeCacheTTL time.Duration
	ReadOnly       bool // dry runs: never write cache state
}

func Live(home string, env []string, reg provider.Registry, opts Options) Sources {
	runner := Commands{Home: home}
	snapDir := SnapshotDir(home, lookupEnvValue(env, "XDG_STATE_HOME"))
	return Sources{"codex": Codex{runner, home, env, reg}, "claude": Claude{Registry: reg, Runner: runner, Home: home, Env: env, SnapshotDir: snapDir, CacheDir: filepath.Dir(snapDir), CacheTTL: opts.ClaudeCacheTTL, ReadOnly: opts.ReadOnly}, "grok": Grok{Runner: runner, Env: env, Home: home, Registry: reg, CacheDir: filepath.Dir(snapDir), CacheTTL: opts.ClaudeCacheTTL, ReadOnly: opts.ReadOnly}, "agy": Agy{runner, home, env, reg}}
}
