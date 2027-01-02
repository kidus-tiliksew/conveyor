package github

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const githubAPIBaseURL = "https://api.github.com"

var (
	defaultRESTHTTPClient = http.DefaultClient
	defaultRESTBaseURL    = githubAPIBaseURL
)

type credentialContextKey struct{}

type Credential struct {
	Token    string
	Identity string
}

// WithCredential binds the explicit stored credential used by subsequent
// forge operations. The value is never read from process environment state.
func WithCredential(ctx context.Context, token, identity string) context.Context {
	return context.WithValue(ctx, credentialContextKey{}, Credential{Token: token, Identity: identity})
}

func credentialFromContext(ctx context.Context) (Credential, bool) {
	credential, ok := ctx.Value(credentialContextKey{}).(Credential)
	credential.Token = strings.TrimSpace(credential.Token)
	credential.Identity = strings.TrimSpace(credential.Identity)
	return credential, ok && credential.Token != ""
}

func ghWithTokenAndIdentity(token, identity string) ghRunner {
	return newRESTRunner(defaultRESTHTTPClient, defaultRESTBaseURL, token, identity)
}

// RESTRunner returns the explicit-token operation seam used by the monitor.
// It never consults process environment or host credential state.
func RESTRunner(token, identity string) func(context.Context, ...string) ([]byte, error) {
	return ghWithTokenAndIdentity(token, identity)
}

type requestGateKey struct{}

// WithRequestGate makes gate decide right before each GitHub request under ctx
// whether it may go out. Background work of a workspace sets one, and a person's
// own request and a queue job set none.
func WithRequestGate(ctx context.Context, gate func(context.Context) error) context.Context {
	return context.WithValue(ctx, requestGateKey{}, gate)
}

// CheckRequestGate asks the gate of ctx. Work that does something else than a
// GitHub request asks it here, too. Without a gate nothing is read.
func CheckRequestGate(ctx context.Context) error {
	if gate, ok := ctx.Value(requestGateKey{}).(func(context.Context) error); ok {
		return gate(ctx)
	}
	return nil
}

// RequestRefusedError is a gate's refusal. No request went out, so it is no
// answer of GitHub, has no forge category, and is never recorded as a result.
type RequestRefusedError struct {
	// Unread is set when the workspace state could not be read. The work can be
	// tried again. Otherwise the workspace was archived and the work is over.
	Unread bool
}

func (e *RequestRefusedError) Error() string {
	if e.Unread {
		return "the state of the workspace could not be read, so its background work stopped"
	}
	return "the workspace was archived, so its background work stopped"
}

// RequestRefused returns the gate's refusal that err carries, or nil.
func RequestRefused(err error) *RequestRefusedError {
	var refused *RequestRefusedError
	errors.As(err, &refused)
	return refused
}

// GatedClient returns the client for one request under ctx. A redirect is a
// request of its own, so it asks the gate, too. Without a gate the client is
// returned as it is.
func GatedClient(ctx context.Context, client *http.Client) *http.Client {
	if ctx.Value(requestGateKey{}) == nil {
		return client
	}
	gated, follow := *client, client.CheckRedirect
	gated.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := CheckRequestGate(ctx); err != nil {
			return err
		}
		if follow != nil {
			return follow(req, via)
		}
		// The rule of a client that has none.
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &gated
}

type restClient struct {
	http     *http.Client
	baseURL  string
	token    string
	identity string
}

type secretSafeError struct {
	message string
	err     error
}

func (e *secretSafeError) Error() string { return e.message }
func (e *secretSafeError) Unwrap() error { return e.err }

func newRESTRunner(client *http.Client, baseURL, token, identity string) ghRunner {
	api := &restClient{http: client, baseURL: strings.TrimRight(baseURL, "/"), token: strings.TrimSpace(token), identity: strings.TrimSpace(identity)}
	return api.run
}

func (c *restClient) run(ctx context.Context, args ...string) ([]byte, error) {
	if c.token == "" {
		return nil, PermissionError(fmt.Errorf("%s is missing; add or replace it in settings", c.identityLabel()))
	}
	if len(args) == 0 {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("GitHub REST operation is required")}
	}
	switch args[0] {
	case "api":
		return c.api(ctx, args[1:]...)
	case "issue":
		return c.issue(ctx, args[1:]...)
	case "label":
		return c.label(ctx, args[1:]...)
	case "pr":
		return c.pullRequest(ctx, args[1:]...)
	default:
		return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("unsupported GitHub REST operation %q", args[0])}
	}
}

func (c *restClient) identityLabel() string {
	if c.identity != "" {
		return c.identity
	}
	return "forge token"
}

func (c *restClient) request(ctx context.Context, method, endpoint, accept string, body any) ([]byte, http.Header, int, error) {
	raw, signals, err := c.exchange(ctx, method, endpoint, accept, body)
	return raw, signals.header, signals.Status, err
}

// responseSignals is what a GitHub response states before its body is read:
// its status, the forge category that status decides by itself, its
// headers, and the time they arrived. exchange takes them as soon as the
// headers arrive and returns them on every path after that, so a body that
// cannot be read, is cut short, or is not what the caller expects loses
// none of them. Received is false when no response arrived: a connect
// failure, a timeout before the headers, or a cancelled context.
type responseSignals struct {
	Received bool `json:"received"`
	Status   int  `json:"status"`
	// Category is the category of a refused status (statusCategory), and
	// empty for a 2xx status.
	Category ForgeErrorCategory `json:"category"`
	header   http.Header
	at       time.Time
}

// readResponseSignals takes the signals of a response from its status line
// and headers alone.
func readResponseSignals(status int, header http.Header, now time.Time) responseSignals {
	return responseSignals{Received: true, Status: status, Category: statusCategory(status, header), header: header, at: now}
}

// statusCategory is the forge category a refused status decides by itself:
// a rate limit for 429, and for 403 or 422 with no request left or a
// Retry-After header, since GitHub can answer abuse protection with either;
// a permission failure for any other 401 or 403; and a status failure for
// every other status outside 2xx. It is empty for a 2xx status.
func statusCategory(status int, header http.Header) ForgeErrorCategory {
	if status >= 200 && status < 300 {
		return ""
	}
	limited := header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != ""
	switch {
	case status == http.StatusTooManyRequests || (status == http.StatusForbidden || status == http.StatusUnprocessableEntity) && limited:
		return ForgeRateLimited
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ForgePermission
	}
	return ForgeStatus
}

// exchange sends one request and reads its answer. The signals of the
// response are taken before its body is read and come back on every path
// after the response arrived. What a caller of request gets is unchanged: a
// body that cannot be read is a forge_response failure whatever the status,
// and a refused status with a readable body is a failure of the category the
// status decides.
//
// Every request to the REST API passes here: first requests, later pages,
// retries, writes, and the App's own token and repository requests. The gate of
// ctx is therefore asked here, right before the request, and nowhere else.
func (c *restClient) exchange(ctx context.Context, method, endpoint, accept string, body any) ([]byte, responseSignals, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, responseSignals{}, &Error{Category: ForgeRequest, Err: fmt.Errorf("encode GitHub REST request: %w", err)}
		}
		payload = bytes.NewReader(encoded)
	}
	requestURL := endpoint
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		requestURL = c.baseURL + "/" + strings.TrimLeft(endpoint, "/")
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, payload)
	if err != nil {
		return nil, responseSignals{}, &Error{Category: ForgeRequest, Err: fmt.Errorf("build GitHub REST request: %w", err)}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := CheckRequestGate(ctx); err != nil {
		return nil, responseSignals{}, err
	}
	response, err := GatedClient(ctx, c.http).Do(req)
	if refused := RequestRefused(err); refused != nil {
		if response != nil {
			response.Body.Close()
		}
		return nil, responseSignals{}, refused
	}
	if err != nil {
		return nil, responseSignals{}, &Error{Category: ForgeRequest, Err: fmt.Errorf("GitHub REST transport: %w", c.safeError(err))}
	}
	defer response.Body.Close()
	signals := readResponseSignals(response.StatusCode, response.Header, time.Now())
	raw, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		return nil, signals, &Error{Category: ForgeResponse, Err: fmt.Errorf("read GitHub REST response: %w", c.safeError(readErr))}
	}
	if signals.Category == "" {
		return raw, signals, nil
	}
	if signals.Category == ForgePermission {
		return nil, signals, &Error{Category: ForgePermission, status: signals.Status, Err: fmt.Errorf("%s is expired, revoked, or lacks permission; replace it in settings (GitHub HTTP %d)", c.identityLabel(), signals.Status)}
	}
	failure := &Error{Category: signals.Category, status: signals.Status, Err: fmt.Errorf("GitHub REST status %d: %s", signals.Status, c.secretSafe(secretSafeMessage(raw)))}
	if signals.Category == ForgeRateLimited {
		failure.RetryAt = rateLimitRetryAt(signals.header, signals.at)
	}
	return nil, signals, failure
}

func (c *restClient) secretSafe(value string) string {
	if c.token == "" {
		return value
	}
	return strings.ReplaceAll(value, c.token, "[REDACTED]")
}

func (c *restClient) safeError(err error) error {
	return &secretSafeError{message: c.secretSafe(err.Error()), err: err}
}

func secretSafeMessage(raw []byte) string {
	var response struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &response) == nil && strings.TrimSpace(response.Message) != "" {
		return strings.TrimSpace(response.Message)
	}
	return http.StatusText(http.StatusBadGateway)
}

func (c *restClient) api(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("GitHub REST endpoint is required")}
	}
	if args[0] == "graphql" {
		return c.graphql(ctx, args[1:]...)
	}
	method, endpoint, accept := http.MethodGet, "", "application/vnd.github+json"
	fields := map[string]any{}
	paginate, slurp, envelope, first := false, false, false, false
	// maxPages bounds a --paginate walk; 0 leaves it unbounded. A walk that
	// reaches the bound while GitHub still names a next page fails instead of
	// returning a truncated list, so a caller never reads absence from pages
	// it did not read.
	maxPages := 0
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--max-pages":
			i++
			if i < len(args) {
				limit, err := strconv.Atoi(args[i])
				if err != nil || limit < 1 {
					return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("GitHub REST page bound %q is not a positive integer", args[i])}
				}
				maxPages = limit
			}
		case "--method":
			i++
			if i < len(args) {
				method = strings.ToUpper(args[i])
			}
		case graphqlRetryEnvelope:
			envelope = true
		case restFirstResponse:
			first = true
		case "--paginate":
			paginate = true
		case "--slurp":
			slurp = true
		case "-H":
			i++
			if i < len(args) && strings.HasPrefix(strings.ToLower(args[i]), "accept:") {
				accept = strings.TrimSpace(strings.TrimPrefix(args[i], "Accept:"))
			}
		case "-f", "-F":
			typed := args[i] == "-F"
			i++
			if i < len(args) {
				addField(fields, args[i], typed)
			}
		case "--jq":
			i++
		default:
			if !strings.HasPrefix(args[i], "-") && endpoint == "" {
				endpoint = args[i]
			}
		}
	}
	if endpoint == "" {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("GitHub REST endpoint is required")}
	}
	if method == http.MethodGet && len(fields) != 0 {
		endpoint = addQuery(endpoint, fields)
		fields = nil
	}
	if envelope && !paginate {
		// As for the GraphQL call, the envelope comes back whenever GitHub
		// answered, also beside the error of a refused status or of a body
		// that could not be read. No answer has no signals.
		api := c
		if first {
			own := *c
			own.http = c.firstResponseClient()
			api = &own
		}
		raw, signals, err := api.exchange(ctx, method, endpoint, accept, fields)
		if !signals.Received {
			return nil, err
		}
		encoded, encodeErr := json.Marshal(lineEnvelope(raw, signals))
		if encodeErr != nil {
			return nil, &Error{Category: ForgeResponse, Err: fmt.Errorf("encode GitHub REST answer: %w", encodeErr)}
		}
		return encoded, err
	}
	if !paginate {
		raw, _, _, err := c.request(ctx, method, endpoint, accept, fields)
		return raw, err
	}
	var pages []json.RawMessage
	next := endpoint
	for next != "" {
		raw, headers, _, err := c.request(ctx, method, next, accept, fields)
		if err != nil {
			return nil, err
		}
		if !json.Valid(raw) {
			return nil, forgeResponseError("parse paginated GitHub REST response")
		}
		pages = append(pages, append(json.RawMessage(nil), raw...))
		next = nextLink(headers.Get("Link"))
		if next != "" && maxPages > 0 && len(pages) >= maxPages {
			return nil, forgeResponseError("GitHub REST response has more than %d pages", maxPages)
		}
	}
	if slurp {
		return json.Marshal(pages)
	}
	return bytes.Join(rawPages(pages), nil), nil
}

func rawPages(pages []json.RawMessage) [][]byte {
	result := make([][]byte, len(pages))
	for i := range pages {
		result[i] = pages[i]
	}
	return result
}

func addField(fields map[string]any, field string, typed bool) {
	key, value, ok := strings.Cut(field, "=")
	if !ok {
		return
	}
	if typed {
		if number, err := strconv.Atoi(value); err == nil {
			fields[key] = number
			return
		}
	}
	fields[key] = value
}

func addQuery(endpoint string, fields map[string]any) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	query := parsed.Query()
	for key, value := range fields {
		query.Set(key, fmt.Sprint(value))
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func nextLink(header string) string {
	for _, item := range strings.Split(header, ",") {
		parts := strings.Split(item, ";")
		if len(parts) == 2 && strings.TrimSpace(parts[1]) == `rel="next"` {
			return strings.Trim(strings.TrimSpace(parts[0]), "<>")
		}
	}
	return ""
}

// graphqlRetryEnvelope is the flag with which a caller asks the GraphQL
// call, or one REST read, for GitHub's retry signals beside the body. Only
// the line read and the commit proof pass it. Every other caller gets the
// body alone, as before.
const graphqlRetryEnvelope = "--retry-envelope"

// restFirstResponse is the flag with which the commit proof asks one REST
// read to answer from the first response GitHub sends to exactly that
// request: no redirect is followed, whatever its status, and the request
// goes out on a connection of its own, so the transport never sends it a
// second time after a reused connection fails (component-production-
// feedback invariant 8). Only the commit proof passes it; every other read
// keeps the client's own redirect and connection behavior.
const restFirstResponse = "--first-response"

// firstResponseClient is the client of a restFirstResponse read: the
// configured client with redirects refused, and a transport that hands any
// 3xx back as the answer with its own status and retry signals. When the
// transport is Go's *http.Transport (the production default), it is a copy
// with keep-alives off and HTTP/2 off: no connection is reused, so the
// HTTP/1.1 resend of a request written on a reused connection cannot
// happen, and the HTTP/2 resend of a refused stream cannot happen either.
// Another RoundTripper is used as configured.
func (c *restClient) firstResponseClient() *http.Client {
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if base, ok := transport.(*http.Transport); ok {
		own := base.Clone()
		own.DisableKeepAlives = true
		own.ForceAttemptHTTP2 = false
		own.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		// TLS offers only HTTP/1.1, so a server that speaks HTTP/2 never
		// selects it for the proof.
		if own.TLSClientConfig == nil {
			own.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		own.TLSClientConfig.NextProtos = []string{"http/1.1"}
		transport = own
	}
	client.Transport = firstResponseTransport{next: transport}
	return &client
}

// firstResponseTransport removes the Location header of a 3xx answer
// before the client sees it. The client parses Location before it asks
// CheckRedirect, and an unparsable one would fail the read with no
// response, losing the answer's status and retry signals; a 3xx with no
// Location is returned to the caller as is.
type firstResponseTransport struct {
	next http.RoundTripper
}

func (t firstResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(req)
	if response != nil && response.StatusCode >= 300 && response.StatusCode < 400 {
		response.Header.Del("Location")
	}
	return response, err
}

// graphqlEnvelope is the answer of a GraphQL call made with
// graphqlRetryEnvelope: the body as GitHub sent it, and the signals of the
// same HTTP response, taken before its body was read. GitHub answers a
// GraphQL rate limit with HTTP 200, so these headers are the only place its
// retry time appears. Each of the three retry signals is read on its own
// (retryAfterSignal, resetSignal, noRequestLeftSignal) into a usable time,
// or no time, which is the zero time; one signal that cannot be used never
// changes what another one gives. No usable time lies past the year 9999,
// so the envelope always encodes. The caller
// decides from these and the body which time and category apply.
type graphqlEnvelope struct {
	Body []byte `json:"body"`
	responseSignals
	RetryAfter    time.Time `json:"retry_after"`
	Reset         time.Time `json:"reset"`
	RemainingZero bool      `json:"remaining_zero"`
}

// lineEnvelope builds the envelope of one response from its signals. A 403
// or 422 that states no request is left is a rate limit for the line read
// even when statusCategory, which every caller shares, reads the header
// more narrowly, such as "00": the line read never treats a stated limit as
// something else.
func lineEnvelope(raw []byte, signals responseSignals) graphqlEnvelope {
	envelope := graphqlEnvelope{
		Body:            raw,
		responseSignals: signals,
		RetryAfter:      retryAfterSignal(signals.header, signals.at),
		Reset:           resetSignal(signals.header),
		RemainingZero:   noRequestLeftSignal(signals.header),
	}
	if envelope.RemainingZero && (signals.Status == http.StatusForbidden || signals.Status == http.StatusUnprocessableEntity) {
		envelope.Category = ForgeRateLimited
	}
	return envelope
}

// maxRetryAfterSeconds is the longest Retry-After delay that a Go duration
// holds, about 292 years. A longer delay is no usable time.
const maxRetryAfterSeconds = uint64(1<<63-1) / uint64(time.Second)

// maxResetSeconds is the last second of the year 9999 in Unix seconds, the
// latest time JSON carries. A later reset is no usable time.
const maxResetSeconds = 253402300799

// headerDigits reads a header value of decimal digits only, the form
// GitHub and HTTP use for these headers, after HTTP has removed the
// optional whitespace around it. A value with a sign, a decimal point, a
// space inside, or any other character is not a number. ok is false for
// such a value and when the number does not fit in 64 bits.
func headerDigits(value string) (n uint64, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(value, 10, 64)
	return n, err == nil
}

// retryAfterSignal is the usable time Retry-After states, or the zero time.
// A value is either a delay in whole seconds after now, up to
// maxRetryAfterSeconds, or an HTTP date in any of the three forms HTTP
// allows (IMF-fixdate, RFC 850, asctime). Zero seconds or a past date is a
// usable time that asks for no wait. When the header is sent more than
// once, the latest usable time of its values is kept, so that no request is
// sent before any time GitHub stated; an unusable value adds nothing.
func retryAfterSignal(header http.Header, now time.Time) time.Time {
	var at time.Time
	for _, value := range header.Values("Retry-After") {
		value = strings.TrimSpace(value)
		var usable time.Time
		if seconds, ok := headerDigits(value); ok {
			if seconds <= maxRetryAfterSeconds {
				usable = now.Add(time.Duration(seconds) * time.Second).UTC()
			}
		} else if date, err := http.ParseTime(value); err == nil && date.Year() <= 9999 {
			usable = date.UTC()
		}
		at = laterTime(at, usable)
	}
	return at
}

// resetSignal is the usable time X-RateLimit-Reset states in Unix seconds,
// up to maxResetSeconds, or the zero time. Zero is the Unix epoch, and it
// and any past time are usable times that ask for no wait. When the header
// is sent more than once, the latest usable time is kept.
func resetSignal(header http.Header) time.Time {
	var at time.Time
	for _, value := range header.Values("X-RateLimit-Reset") {
		if seconds, ok := headerDigits(value); ok && seconds <= maxResetSeconds {
			at = laterTime(at, time.Unix(int64(seconds), 0).UTC())
		}
	}
	return at
}

// noRequestLeftSignal reports whether X-RateLimit-Remaining states that no
// request is left: a value of digits only whose number is 0. Any other
// value, a positive count or one that is not a number, states nothing about
// a wait. When the header is sent more than once, one value of 0 is enough.
func noRequestLeftSignal(header http.Header) bool {
	for _, value := range header.Values("X-RateLimit-Remaining") {
		if n, ok := headerDigits(value); ok && n == 0 {
			return true
		}
	}
	return false
}

func (c *restClient) graphql(ctx context.Context, args ...string) ([]byte, error) {
	query := ""
	variables := map[string]any{}
	envelope := false
	for i := 0; i < len(args); i++ {
		if args[i] == graphqlRetryEnvelope {
			envelope = true
			continue
		}
		if (args[i] == "-f" || args[i] == "-F") && i+1 < len(args) {
			typed := args[i] == "-F"
			i++
			key, value, ok := strings.Cut(args[i], "=")
			if !ok {
				continue
			}
			if key == "query" {
				query = value
			} else {
				addField(variables, key+"="+value, typed)
			}
		}
	}
	request := map[string]any{"query": query, "variables": variables}
	if !envelope {
		raw, _, _, err := c.request(ctx, http.MethodPost, "graphql", "application/vnd.github+json", request)
		return raw, err
	}
	// With the flag, the envelope comes back whenever GitHub answered, also
	// beside the error of a refused status or of a body that could not be
	// read, so the line read reads the status and retry signals of every
	// response. No answer, such as a transport failure or a timeout, has no
	// signals.
	raw, signals, err := c.exchange(ctx, http.MethodPost, "graphql", "application/vnd.github+json", request)
	if !signals.Received {
		return nil, err
	}
	encoded, encodeErr := json.Marshal(lineEnvelope(raw, signals))
	if encodeErr != nil {
		return nil, &Error{Category: ForgeResponse, Err: fmt.Errorf("encode GitHub GraphQL answer: %w", encodeErr)}
	}
	return encoded, err
}

func option(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func (c *restClient) issue(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("GitHub issue operation is required")}
	}
	repo := option(args, "--repo")
	switch args[0] {
	case "list":
		endpoint := fmt.Sprintf("repos/%s/issues?state=%s&labels=%s&per_page=100", repo, url.QueryEscape(option(args, "--state")), url.QueryEscape(option(args, "--label")))
		var issues []json.RawMessage
		for endpoint != "" {
			raw, headers, _, err := c.request(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil)
			if err != nil {
				return nil, err
			}
			var page []json.RawMessage
			if json.Unmarshal(raw, &page) != nil {
				return nil, forgeResponseError("parse GitHub issue listing")
			}
			for _, row := range page {
				// GitHub lists pull requests as issues and marks them with this
				// member. A labelled pull request is no work to file.
				var kind struct {
					PullRequest json.RawMessage `json:"pull_request"`
				}
				if json.Unmarshal(row, &kind) != nil {
					return nil, forgeResponseError("parse GitHub issue listing")
				}
				if len(kind.PullRequest) == 0 {
					issues = append(issues, row)
				}
			}
			endpoint = nextLink(headers.Get("Link"))
		}
		raw, err := json.Marshal(issues)
		if err != nil {
			return nil, forgeResponseError("encode GitHub issue listing")
		}
		return normalizeIssues(raw)
	case "create":
		raw, _, _, err := c.request(ctx, http.MethodPost, "repos/"+repo+"/issues", "application/vnd.github+json", map[string]any{"title": option(args, "--title"), "body": option(args, "--body")})
		if err != nil {
			return nil, err
		}
		return jsonStringField(raw, "html_url")
	case "view":
		raw, _, _, err := c.request(ctx, http.MethodGet, fmt.Sprintf("repos/%s/issues/%s", repo, args[1]), "application/vnd.github+json", nil)
		if err != nil {
			return nil, err
		}
		return normalizeIssue(raw)
	case "edit":
		body := map[string]any{}
		if value := option(args, "--body"); value != "" {
			body["body"] = value
		}
		if remove, add := option(args, "--remove-label"), option(args, "--add-label"); remove != "" || add != "" {
			raw, _, _, err := c.request(ctx, http.MethodGet, fmt.Sprintf("repos/%s/issues/%s", repo, args[1]), "application/vnd.github+json", nil)
			if err != nil {
				return nil, err
			}
			var current struct {
				Labels []struct {
					Name string `json:"name"`
				} `json:"labels"`
			}
			if json.Unmarshal(raw, &current) != nil {
				return nil, forgeResponseError("parse issue labels")
			}
			labels := []string{}
			for _, label := range current.Labels {
				if label.Name != remove {
					labels = append(labels, label.Name)
				}
			}
			if add != "" {
				labels = append(labels, add)
			}
			body["labels"] = labels
		}
		raw, _, _, err := c.request(ctx, http.MethodPatch, fmt.Sprintf("repos/%s/issues/%s", repo, args[1]), "application/vnd.github+json", body)
		return raw, err
	case "comment":
		raw, _, _, err := c.request(ctx, http.MethodPost, fmt.Sprintf("repos/%s/issues/%s/comments", repo, args[1]), "application/vnd.github+json", map[string]any{"body": option(args, "--body")})
		return raw, err
	default:
		return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("unsupported GitHub issue operation %q", args[0])}
	}
}

func (c *restClient) label(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) < 2 || args[0] != "create" {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("unsupported GitHub label operation")}
	}
	repo, name := option(args, "--repo"), args[1]
	body := map[string]any{"name": name, "color": option(args, "--color"), "description": option(args, "--description")}
	raw, _, status, err := c.request(ctx, http.MethodPost, "repos/"+repo+"/labels", "application/vnd.github+json", body)
	if err == nil {
		return raw, nil
	}
	if status != http.StatusUnprocessableEntity {
		return nil, err
	}
	delete(body, "name")
	raw, _, _, err = c.request(ctx, http.MethodPatch, "repos/"+repo+"/labels/"+url.PathEscape(name), "application/vnd.github+json", body)
	return raw, err
}

func (c *restClient) pullRequest(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, &Error{Category: ForgeRequest, Err: errors.New("GitHub pull request operation is required")}
	}
	repo := option(args, "--repo")
	switch args[0] {
	case "list":
		owner, _, _ := strings.Cut(repo, "/")
		endpoint := fmt.Sprintf("repos/%s/pulls?head=%s&state=%s", repo, url.QueryEscape(owner+":"+option(args, "--head")), option(args, "--state"))
		raw, _, _, err := c.request(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil)
		if err != nil {
			return nil, err
		}
		var pulls []struct {
			URL string `json:"html_url"`
		}
		if json.Unmarshal(raw, &pulls) != nil {
			return nil, forgeResponseError("parse pull request listing")
		}
		if len(pulls) == 0 {
			return []byte{}, nil
		}
		return []byte(pulls[0].URL), nil
	case "view":
		raw, err := c.pullForBranch(ctx, repo, args[1])
		if err != nil {
			return nil, err
		}
		if option(args, "--jq") == ".body" {
			return jsonStringField(raw, "body")
		}
		return normalizePull(raw)
	case "create":
		raw, _, _, err := c.request(ctx, http.MethodPost, "repos/"+repo+"/pulls", "application/vnd.github+json", map[string]any{"head": option(args, "--head"), "base": option(args, "--base"), "title": option(args, "--title"), "body": option(args, "--body")})
		if err != nil {
			return nil, err
		}
		return jsonStringField(raw, "html_url")
	case "edit":
		raw, err := c.pullForBranch(ctx, repo, args[1])
		if err != nil {
			return nil, err
		}
		number, err := jsonIntField(raw, "number")
		if err != nil {
			return nil, err
		}
		raw, _, _, err = c.request(ctx, http.MethodPatch, fmt.Sprintf("repos/%s/pulls/%d", repo, number), "application/vnd.github+json", map[string]any{"body": option(args, "--body")})
		return raw, err
	case "merge":
		raw, _, _, err := c.request(ctx, http.MethodPut, fmt.Sprintf("repos/%s/pulls/%s/merge", repo, args[1]), "application/vnd.github+json", mergePayload(ctx))
		return raw, err
	case "diff":
		raw, err := c.pullForBranch(ctx, repo, args[1])
		if err != nil {
			return nil, err
		}
		number, err := jsonIntField(raw, "number")
		if err != nil {
			return nil, err
		}
		raw, _, _, err = c.request(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d", repo, number), "application/vnd.github.v3.diff", nil)
		return raw, err
	default:
		return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("unsupported GitHub pull request operation %q", args[0])}
	}
}

func (c *restClient) pullForBranch(ctx context.Context, repo, branch string) ([]byte, error) {
	owner, _, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("invalid GitHub repository %q", repo)}
	}
	raw, _, _, err := c.request(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls?head=%s&state=all&per_page=1", repo, url.QueryEscape(owner+":"+branch)), "application/vnd.github+json", nil)
	if err != nil {
		return nil, err
	}
	var pulls []json.RawMessage
	if json.Unmarshal(raw, &pulls) != nil {
		return nil, forgeResponseError("parse pull request for branch %s", branch)
	}
	if len(pulls) == 0 {
		return nil, &Error{Category: ForgeStatus, Err: fmt.Errorf("%w for branch %s", ErrPullRequestNotFound, branch)}
	}
	var summary struct {
		Number int `json:"number"`
	}
	if json.Unmarshal(pulls[0], &summary) != nil || summary.Number == 0 {
		return nil, forgeResponseError("parse pull request for branch %s", branch)
	}
	return c.pullForNumber(ctx, repo, summary.Number)
}

func (c *restClient) pullForNumber(ctx context.Context, repo string, number int) ([]byte, error) {
	if number <= 0 || strings.Count(repo, "/") != 1 {
		return nil, &Error{Category: ForgeRequest, Err: fmt.Errorf("invalid GitHub repository or pull request")}
	}
	raw, _, status, err := c.request(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d", repo, number), "application/vnd.github+json", nil)
	if err != nil {
		if status == http.StatusNotFound {
			return nil, &Error{Category: ForgeStatus, Err: fmt.Errorf("%w for pull request %d", ErrPullRequestNotFound, number)}
		}
		return nil, err
	}
	return raw, nil
}

func mergePayload(ctx context.Context) map[string]any {
	payload := map[string]any{"merge_method": "merge"}
	if message, ok := ctx.Value(mergeMessageKey{}).(string); ok && message != "" {
		payload["commit_message"] = message
	}
	if head, ok := ctx.Value(expectedHeadKey{}).(string); ok && head != "" {
		payload["sha"] = head
	}
	return payload
}

func normalizePull(raw []byte) ([]byte, error) {
	var pull struct {
		Number   int    `json:"number"`
		URL      string `json:"html_url"`
		State    string `json:"state"`
		MergedAt any    `json:"merged_at"`
		MergedBy struct {
			Login string `json:"login"`
		} `json:"merged_by"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
		Body           string `json:"body"`
		Head           struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if json.Unmarshal(raw, &pull) != nil {
		return nil, forgeResponseError("parse GitHub pull request response")
	}
	mergeable := "UNKNOWN"
	if pull.Mergeable != nil {
		if *pull.Mergeable {
			mergeable = "MERGEABLE"
		} else {
			mergeable = "CONFLICTING"
		}
	}
	return json.Marshal(map[string]any{"number": pull.Number, "url": pull.URL, "state": strings.ToUpper(pull.State), "mergedAt": pull.MergedAt, "mergedBy": strings.TrimSpace(pull.MergedBy.Login), "mergeCommit": strings.TrimSpace(pull.MergeCommitSHA), "mergeable": mergeable, "mergeableState": pull.MergeableState, "headRefOid": pull.Head.SHA, "headRefName": pull.Head.Ref, "baseRefOid": pull.Base.SHA, "baseRefName": pull.Base.Ref, "body": pull.Body})
}

func normalizeIssues(raw []byte) ([]byte, error) {
	var issues []json.RawMessage
	if json.Unmarshal(raw, &issues) != nil {
		return nil, forgeResponseError("parse GitHub issue listing")
	}
	normalized := make([]json.RawMessage, 0, len(issues))
	for _, issue := range issues {
		value, err := normalizeIssue(issue)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, value)
	}
	return json.Marshal(normalized)
}

func normalizeIssue(raw []byte) ([]byte, error) {
	var issue struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		URL    string `json:"html_url"`
	}
	if json.Unmarshal(raw, &issue) != nil || issue.Number == 0 {
		return nil, forgeResponseError("parse GitHub issue response")
	}
	return json.Marshal(Issue{Number: issue.Number, Title: issue.Title, Body: issue.Body, URL: issue.URL})
}

func jsonStringField(raw []byte, key string) ([]byte, error) {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return nil, forgeResponseError("parse GitHub REST response")
	}
	var result string
	if json.Unmarshal(value[key], &result) != nil || result == "" {
		return nil, forgeResponseError("parse GitHub REST response field %s", key)
	}
	return []byte(result), nil
}

func jsonIntField(raw []byte, key string) (int, error) {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return 0, forgeResponseError("parse GitHub REST response")
	}
	var result int
	if json.Unmarshal(value[key], &result) != nil || result == 0 {
		return 0, forgeResponseError("parse GitHub REST response field %s", key)
	}
	return result, nil
}

// EnsureBranch makes branch exist on repo, creating it at the commit fromBase
// names when it is absent. It is the control-plane App act that ensures a
// crate's configured branch when an implement order of a member task is
// claimed (req-crates AC-7.3; DEC-155(7); DEC-59). It runs only GitHub REST
// calls and no local Git (DEC-95). The credential is the one WithCredential
// bound, so the caller mints and repository-checks it as every other App
// act does (component-git-delivery invariant 23).
//
// created is true only when this call created the ref. A 422 that is not a
// rate limit is success only when a second read finds the branch, which
// means another claim created it concurrently; otherwise the 422 is
// returned. The act never retries: its caller decides.
func EnsureBranch(ctx context.Context, repo, branch, fromBase string) (created bool, err error) {
	credential, ok := credentialFromContext(ctx)
	if !ok {
		return false, PermissionError(errors.New("workspace forge token is required; add or replace it in workspace settings"))
	}
	client := &restClient{http: defaultRESTHTTPClient, baseURL: strings.TrimRight(defaultRESTBaseURL, "/"), token: credential.Token, identity: credential.Identity}
	return client.ensureBranch(ctx, repo, branch, fromBase)
}

func (c *restClient) ensureBranch(ctx context.Context, repo, branch, fromBase string) (bool, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(repo, "?#%\\ ") {
		return false, &Error{Category: ForgeRequest, Err: fmt.Errorf("ensure branch: invalid repository %q", repo)}
	}
	branchPath, err := branchRefPath(branch)
	if err != nil {
		return false, err
	}
	basePath, err := branchRefPath(fromBase)
	if err != nil {
		return false, err
	}
	if _, found, err := c.readBranchRef(ctx, repo, branchPath); err != nil || found {
		return false, err
	}
	baseSHA, found, err := c.readBranchRef(ctx, repo, basePath)
	if err != nil {
		return false, err
	}
	if !found {
		return false, StatusError(http.StatusNotFound, fmt.Errorf("ensure branch %s on %s: base branch %s does not exist", branch, repo, fromBase))
	}
	_, _, _, err = c.request(ctx, http.MethodPost, "/repos/"+repo+"/git/refs", "application/vnd.github+json", map[string]string{"ref": "refs/heads/" + branch, "sha": baseSHA})
	if err == nil {
		return true, nil
	}
	if HTTPStatus(err) == http.StatusUnprocessableEntity && ErrorCategory(err) == ForgeStatus {
		if _, present, readErr := c.readBranchRef(ctx, repo, branchPath); readErr == nil && present {
			return false, nil
		}
	}
	return false, fmt.Errorf("ensure branch %s on %s: %w", branch, repo, err)
}

// branchRefPath escapes each segment of a branch name for a git/ref path. A
// segment that is empty, a dot segment, or holds a character GitHub's path
// would misread is a request failure, as in resolveBranchHead.
func branchRefPath(branch string) (string, error) {
	segments := strings.Split(branch, "/")
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "?#%\\ ") {
			return "", &Error{Category: ForgeRequest, Err: fmt.Errorf("ensure branch: invalid branch name %q", branch)}
		}
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/"), nil
}

// readBranchRef reads the commit a branch names. A 404 is found false with
// no error; any other failure keeps its category.
func (c *restClient) readBranchRef(ctx context.Context, repo, escapedBranch string) (string, bool, error) {
	raw, _, status, err := c.request(ctx, http.MethodGet, "/repos/"+repo+"/git/ref/heads/"+escapedBranch, "application/vnd.github+json", nil)
	if err != nil {
		if status == http.StatusNotFound && ErrorCategory(err) == ForgeStatus {
			return "", false, nil
		}
		return "", false, err
	}
	var ref struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if json.Unmarshal(raw, &ref) != nil || ref.Object.Type != "commit" {
		return "", false, forgeResponseError("branch ref of %s is not a commit", repo)
	}
	sha, decodeErr := hex.DecodeString(ref.Object.SHA)
	if decodeErr != nil || (len(sha) != 20 && len(sha) != 32) || strings.ToLower(ref.Object.SHA) != ref.Object.SHA {
		return "", false, forgeResponseError("branch ref of %s names no valid commit SHA", repo)
	}
	return ref.Object.SHA, true, nil
}

// compareFileLimit is the most files GitHub's comparison lists. A list that
// reaches it can be cut, and GitHub states no total, so it proves nothing
// about completeness (component-submission-merge invariant 9).
const compareFileLimit = 300

// comparedFile is one changed path of a three-dot comparison. The pointers
// keep a field GitHub left out apart from a zero or empty value.
type comparedFile struct {
	SHA              string  `json:"sha"`
	Filename         string  `json:"filename"`
	PreviousFilename string  `json:"previous_filename"`
	Status           string  `json:"status"`
	Additions        *int    `json:"additions"`
	Deletions        *int    `json:"deletions"`
	Changes          *int    `json:"changes"`
	Patch            *string `json:"patch"`
}

// headTreeEntry is one path of a commit's tree: the file mode and object that
// GitHub's comparison does not state.
type headTreeEntry struct {
	Mode string
	Type string
	SHA  string
}

// IsCleanBaseRebase reports whether newHeadSHA changes exactly what oldHeadSHA
// changes relative to baseBranch: the same paths, file contents, and file
// modes (req-review-gates-evidence AC-4.4). It holds for a rebase onto the
// base branch and for a merge of the base branch into the head. It is proof
// about these two heads only.
//
// It reads the base branch once and pins both three-dot comparisons to that
// commit, so a base that moves between the reads cannot mix two bases. The
// comparison states no file mode, and it reports the same blob for a change
// of mode alone. So every changed path, rename sources included, is also
// read from the tree of each head, where mode, type, and object must match.
//
// The check fails closed. false with no error means that the heads differ or
// that GitHub's answer cannot prove that they match, such as a file list at
// compareFileLimit or a truncated tree. An error means that a read failed or
// an input or answer is malformed. Neither one is proof.
func IsCleanBaseRebase(ctx context.Context, repo, baseBranch, oldHeadSHA, newHeadSHA string) (bool, error) {
	client, err := contextRESTClient(ctx)
	if err != nil {
		return false, err
	}
	return client.isCleanBaseRebase(ctx, repo, baseBranch, oldHeadSHA, newHeadSHA)
}

// contextRESTClient is the client of the credential WithCredential bound.
func contextRESTClient(ctx context.Context) (*restClient, error) {
	credential, ok := credentialFromContext(ctx)
	if !ok {
		return nil, PermissionError(errors.New("workspace forge token is required; add or replace it in workspace settings"))
	}
	return &restClient{http: defaultRESTHTTPClient, baseURL: strings.TrimRight(defaultRESTBaseURL, "/"), token: credential.Token, identity: credential.Identity}, nil
}

func validRepositorySlug(repo string) bool {
	parts := strings.Split(repo, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != "" && !strings.ContainsAny(repo, "?#%\\ ")
}

func (c *restClient) isCleanBaseRebase(ctx context.Context, repo, baseBranch, oldHeadSHA, newHeadSHA string) (bool, error) {
	if !validRepositorySlug(repo) {
		return false, &Error{Category: ForgeRequest, Err: fmt.Errorf("compare rebase: invalid repository %q", repo)}
	}
	if !fullCommitID(oldHeadSHA) || !fullCommitID(newHeadSHA) || oldHeadSHA == newHeadSHA {
		return false, &Error{Category: ForgeRequest, Err: errors.New("compare rebase: two distinct full commit IDs are required")}
	}
	basePath, err := branchRefPath(baseBranch)
	if err != nil {
		return false, err
	}
	baseSHA, found, err := c.readBranchRef(ctx, repo, basePath)
	if err != nil {
		return false, fmt.Errorf("compare rebase: read base branch %s: %w", baseBranch, err)
	}
	if !found {
		return false, StatusError(http.StatusNotFound, fmt.Errorf("compare rebase on %s: base branch %s does not exist", repo, baseBranch))
	}
	oldFiles, oldComplete, err := c.readComparedFiles(ctx, repo, baseSHA, oldHeadSHA)
	if err != nil {
		return false, err
	}
	newFiles, newComplete, err := c.readComparedFiles(ctx, repo, baseSHA, newHeadSHA)
	if err != nil {
		return false, err
	}
	if !oldComplete || !newComplete || len(oldFiles) != len(newFiles) {
		return false, nil
	}
	for name, before := range oldFiles {
		after, ok := newFiles[name]
		if !ok || !sameComparedFile(before, after) {
			return false, nil
		}
	}
	oldTree, oldWhole, err := c.readHeadTree(ctx, repo, oldHeadSHA)
	if err != nil {
		return false, err
	}
	newTree, newWhole, err := c.readHeadTree(ctx, repo, newHeadSHA)
	if err != nil {
		return false, err
	}
	// A truncated tree cannot tell a deleted path from one it left out.
	if !oldWhole || !newWhole {
		return false, nil
	}
	for name, file := range newFiles {
		before, inOld := oldTree[name]
		after, inNew := newTree[name]
		if file.Status == "removed" {
			if inOld || inNew {
				return false, nil
			}
		} else if !inOld || !inNew || before != after || after.SHA != file.SHA {
			// The object is compared even when both patches match: equal
			// patches can stand on different file contents.
			return false, nil
		}
		if file.PreviousFilename == "" {
			continue
		}
		// A rename removes its source and a copy keeps it. Either way, both
		// heads must hold the same entry, or both must hold none.
		sourceBefore, sourceInOld := oldTree[file.PreviousFilename]
		sourceAfter, sourceInNew := newTree[file.PreviousFilename]
		if sourceInOld != sourceInNew || sourceBefore != sourceAfter {
			return false, nil
		}
	}
	return true, nil
}

// sameComparedFile compares every field that GitHub states for a changed
// path, byte for byte. An unknown status is never proof. The blob must be
// named and equal, which also covers a binary or oversized file whose patch
// GitHub leaves out, and a patch that only one side carries is a difference.
func sameComparedFile(a, b comparedFile) bool {
	switch a.Status {
	case "added", "removed", "modified", "renamed", "copied", "changed":
	default:
		return false
	}
	if a.Status != b.Status || a.PreviousFilename != b.PreviousFilename ||
		*a.Additions != *b.Additions || *a.Deletions != *b.Deletions || *a.Changes != *b.Changes {
		return false
	}
	if (a.Patch == nil) != (b.Patch == nil) || (a.Patch != nil && *a.Patch != *b.Patch) {
		return false
	}
	return a.SHA != "" && a.SHA == b.SHA
}

// readComparedFiles reads the changed files of base...head by name. complete
// is false when the list reaches compareFileLimit. An answer for another
// base, without a file list, with a repeated or unsafe path, or with a count
// left out is an error.
func (c *restClient) readComparedFiles(ctx context.Context, repo, baseSHA, headSHA string) (files map[string]comparedFile, complete bool, err error) {
	raw, _, _, err := c.request(ctx, http.MethodGet, "/repos/"+repo+"/compare/"+baseSHA+"..."+headSHA+"?per_page=1&page=1", "application/vnd.github+json", nil)
	if err != nil {
		return nil, false, fmt.Errorf("compare head %s: %w", headSHA, err)
	}
	var comparison struct {
		BaseCommit struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Files *[]comparedFile `json:"files"`
	}
	if json.Unmarshal(raw, &comparison) != nil || comparison.Files == nil || comparison.BaseCommit.SHA != baseSHA || comparison.MergeBaseCommit.SHA == "" {
		return nil, false, fmt.Errorf("compare head %s: %w", headSHA, forgeResponseError("missing or malformed comparison"))
	}
	if len(*comparison.Files) >= compareFileLimit {
		return nil, false, nil
	}
	files, err = indexComparedFiles(*comparison.Files)
	if err != nil {
		return nil, false, fmt.Errorf("compare head %s: %w", headSHA, err)
	}
	return files, true, nil
}

// indexComparedFiles checks every changed file of one comparison and indexes
// it by name. A repeated or unsafe name, a rename without its old name, or a
// count left out is an error, because a reader that guessed could hide a
// change.
func indexComparedFiles(list []comparedFile) (map[string]comparedFile, error) {
	files := make(map[string]comparedFile, len(list))
	for _, file := range list {
		_, repeated := files[file.Filename]
		if repeated || !repositoryPath(file.Filename) || (file.PreviousFilename != "" && !repositoryPath(file.PreviousFilename)) ||
			(file.Status == "renamed" && file.PreviousFilename == "") || file.Additions == nil || file.Deletions == nil || file.Changes == nil {
			return nil, forgeResponseError("malformed or repeated changed file")
		}
		files[file.Filename] = file
	}
	return files, nil
}

// repositoryPath reports whether name is a clean repository-relative path.
func repositoryPath(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "../") &&
		!strings.Contains(name, "\x00") && path.Clean(name) == name
}

// readHeadTree reads every path of a commit's tree. complete is false when
// GitHub truncated the tree.
func (c *restClient) readHeadTree(ctx context.Context, repo, headSHA string) (entries map[string]headTreeEntry, complete bool, err error) {
	raw, _, _, err := c.request(ctx, http.MethodGet, "/repos/"+repo+"/git/commits/"+headSHA, "application/vnd.github+json", nil)
	if err != nil {
		return nil, false, fmt.Errorf("read commit %s: %w", headSHA, err)
	}
	var commit struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if json.Unmarshal(raw, &commit) != nil || commit.SHA != headSHA || !fullCommitID(commit.Tree.SHA) {
		return nil, false, fmt.Errorf("read commit %s: %w", headSHA, forgeResponseError("missing or malformed commit tree"))
	}
	raw, _, _, err = c.request(ctx, http.MethodGet, "/repos/"+repo+"/git/trees/"+commit.Tree.SHA+"?recursive=1", "application/vnd.github+json", nil)
	if err != nil {
		return nil, false, fmt.Errorf("read tree of %s: %w", headSHA, err)
	}
	var tree struct {
		SHA       string `json:"sha"`
		Truncated *bool  `json:"truncated"`
		Entries   *[]struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
	}
	if json.Unmarshal(raw, &tree) != nil || tree.SHA != commit.Tree.SHA || tree.Truncated == nil || tree.Entries == nil {
		return nil, false, fmt.Errorf("read tree of %s: %w", headSHA, forgeResponseError("missing or malformed tree"))
	}
	if *tree.Truncated {
		return nil, false, nil
	}
	entries = make(map[string]headTreeEntry, len(*tree.Entries))
	for _, entry := range *tree.Entries {
		if _, repeated := entries[entry.Path]; repeated || entry.Path == "" || entry.Mode == "" || entry.Type == "" || entry.SHA == "" {
			return nil, false, fmt.Errorf("read tree of %s: %w", headSHA, forgeResponseError("malformed or repeated tree entry"))
		}
		entries[entry.Path] = headTreeEntry{Mode: entry.Mode, Type: entry.Type, SHA: entry.SHA}
	}
	return entries, true, nil
}

// UpdatePullRequestBranch asks GitHub to merge the base branch into a pull
// request's head branch. expectedHeadSHA pins the request, so GitHub refuses
// it when the head moved since it was read (req-review-gates-evidence
// AC-4.5). GitHub answers 202 and updates the branch later: a nil error means
// that GitHub accepted the request, not that the head moved.
func UpdatePullRequestBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) error {
	client, err := contextRESTClient(ctx)
	if err != nil {
		return err
	}
	return client.updatePullRequestBranch(ctx, repo, number, expectedHeadSHA)
}

func (c *restClient) updatePullRequestBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) error {
	if !validRepositorySlug(repo) || number <= 0 || !fullCommitID(expectedHeadSHA) {
		return &Error{Category: ForgeRequest, Err: fmt.Errorf("update pull request branch %s#%d: a repository, a pull request number, and a full head commit ID are required", repo, number)}
	}
	_, _, status, err := c.request(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/pulls/%d/update-branch", repo, number), "application/vnd.github+json", map[string]string{"expected_head_sha": expectedHeadSHA})
	if err != nil {
		return fmt.Errorf("update pull request branch %s#%d: %w", repo, number, err)
	}
	if status != http.StatusAccepted {
		return fmt.Errorf("update pull request branch %s#%d: %w", repo, number, forgeResponseError("GitHub answered HTTP %d, not 202", status))
	}
	return nil
}
