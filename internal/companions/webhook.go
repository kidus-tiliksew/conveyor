package companions

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Delivery outcome classes recorded on the connection. None holds response
// text or raw network error text (component-companions, State and failure).
const (
	ClassHTTPStatus     = "http_status"
	ClassRedirect       = "redirect"
	ClassTimeout        = "timeout"
	ClassNetwork        = "network"
	ClassBlockedAddress = "blocked_address"
	ClassBlockedURL     = "blocked_url"
	ClassRevoked        = "revoked"
	ClassInvalidJob     = "invalid_job"
)

// DeliveryTimeout bounds one webhook attempt.
const DeliveryTimeout = 10 * time.Second

// errBlockedAddress is the dial refusal of an unsafe destination.
var errBlockedAddress = errors.New("companion webhook destination address is blocked")

// blockedPrefixes are destinations outside the public internet that the
// netip predicates do not already name.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// PublicAddress reports whether addr is a destination a webhook may reach:
// not loopback, private, link-local, multicast, unspecified, or reserved,
// in IPv4, IPv6, or IPv4-mapped IPv6 form (component-companions invariant 8).
func PublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	if addr.Is4() && addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// Deliverer runs companion_webhook_delivery jobs. Before each attempt it
// rereads the connection's revocation, owner, subscription, and URL; a
// connection that no longer receives the event drops the job without a send.
// Every attempt sends the job's saved body, timestamp, and signature.
type Deliverer struct {
	Store store.CompanionStore
	Now   func() time.Time
	Logf  func(string, ...any)

	// allowAddress and tlsConfig are the test-only destination override:
	// only a test in this package sets them, and no configuration or
	// environment variable reaches them.
	allowAddress func(netip.Addr) bool
	tlsConfig    *tls.Config
	// timeout replaces DeliveryTimeout in tests.
	timeout time.Duration
}

func (d *Deliverer) attemptTimeout() time.Duration {
	if d.timeout > 0 {
		return d.timeout
	}
	return DeliveryTimeout
}

func (d *Deliverer) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Deliverer) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

func (d *Deliverer) addressAllowed(addr netip.Addr) bool {
	if d.allowAddress != nil {
		return d.allowAddress(addr)
	}
	return PublicAddress(addr)
}

// client builds the attempt's HTTP client: no proxy, no redirect following,
// a bounded timeout, and a dialer that checks the address it actually
// connects to, so no second DNS answer can reach an unchecked address.
func (d *Deliverer) client() *http.Client {
	dialer := &net.Dialer{Timeout: d.attemptTimeout(), Control: func(_, address string, _ syscall.RawConn) error {
		addrPort, err := netip.ParseAddrPort(address)
		if err != nil || !d.addressAllowed(addrPort.Addr()) {
			return errBlockedAddress
		}
		return nil
	}}
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: d.attemptTimeout(),
		ForceAttemptHTTP2:   true,
		DisableKeepAlives:   true,
		TLSClientConfig:     d.tlsConfig,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   d.attemptTimeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Work is the companion_webhook_delivery handler. It returns an error only
// for a failure the bounded retry may repair: a non-2xx answer, a timeout,
// or a network error. A blocked destination, a revoked or no longer
// subscribed connection, and invalid job data complete the job.
func (d *Deliverer) Work(ctx context.Context, job queue.Job) error {
	args, err := queue.DecodeArgs[queue.CompanionWebhookDeliveryArgs](job)
	if err == nil && !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		// The arguments are not trusted: each name is quoted and credential
		// shapes are redacted.
		names, _ := redact.New(nil).Redact(fmt.Sprintf("workspace=%q args_workspace=%q", job.WorkspaceID, args.WorkspaceID))
		d.logf("companion webhook not sent: the job data names another workspace, so the job completes. %s", names)
		return nil
	}
	if err != nil || args.DeliveryID == "" || args.CompanionID == "" || len(args.Body) == 0 {
		d.logf("companion webhook not sent: the job data is not valid, so the job completes. workspace=%s", job.WorkspaceID)
		return nil
	}
	// The target read and the status write below name the workspace from args.
	args.WorkspaceID = job.WorkspaceID
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("companion-webhook")), job.WorkspaceID)
	target, ok, err := d.currentTarget(ctx, args)
	if err != nil {
		return fmt.Errorf("companion webhook %s: connection state unavailable", args.DeliveryID)
	}
	if !ok {
		d.record(ctx, args, 0, ClassRevoked)
		return nil
	}
	status, class := d.send(ctx, target.WebhookURL, args)
	d.record(ctx, args, status, class)
	switch class {
	case "", ClassBlockedAddress, ClassBlockedURL:
		return nil
	}
	return fmt.Errorf("companion webhook %s attempt %d: %s", args.DeliveryID, job.Attempt, class)
}

// currentTarget rereads whether the connection still receives the event: it
// is active, its owner is an active operator, it holds a webhook URL, and it
// subscribes to the type. A read error is retryable.
func (d *Deliverer) currentTarget(ctx context.Context, args queue.CompanionWebhookDeliveryArgs) (store.CompanionConnection, bool, error) {
	targets, err := d.Store.ListCompanionWebhookTargets(ctx, args.WorkspaceID, args.EventType)
	if errors.Is(err, store.ErrCompanionValidation) {
		return store.CompanionConnection{}, false, nil
	}
	if err != nil {
		return store.CompanionConnection{}, false, err
	}
	index := slices.IndexFunc(targets, func(c store.CompanionConnection) bool { return c.ID == args.CompanionID })
	if index < 0 {
		return store.CompanionConnection{}, false, nil
	}
	return targets[index], true, nil
}

// send posts the saved body once. It returns the HTTP status, or 0 when no
// response arrived, and the failure class, or "" for a 2xx answer.
func (d *Deliverer) send(ctx context.Context, rawURL string, args queue.CompanionWebhookDeliveryArgs) (int, string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return 0, ClassBlockedURL
	}
	if addr, err := netip.ParseAddr(strings.Trim(parsed.Hostname(), "[]")); err == nil && !d.addressAllowed(addr) {
		return 0, ClassBlockedAddress
	}
	attemptCtx, cancel := context.WithTimeout(ctx, d.attemptTimeout())
	defer cancel()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, parsed.String(), bytes.NewReader(args.Body))
	if err != nil {
		return 0, ClassBlockedURL
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "Conveyor-Companion-Webhook")
	request.Header.Set("X-Conveyor-Delivery", args.DeliveryID)
	request.Header.Set("X-Conveyor-Event", args.EventType)
	request.Header.Set("X-Conveyor-Timestamp", args.Timestamp)
	request.Header.Set("X-Conveyor-Signature-256", args.Signature)
	response, err := d.client().Do(request)
	if err != nil {
		switch {
		case errors.Is(err, errBlockedAddress):
			return 0, ClassBlockedAddress
		case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
			return 0, ClassTimeout
		}
		return 0, ClassNetwork
	}
	// The response body is never read or kept.
	_ = response.Body.Close()
	switch {
	case response.StatusCode >= 200 && response.StatusCode <= 299:
		return response.StatusCode, ""
	case response.StatusCode >= 300 && response.StatusCode <= 399:
		return response.StatusCode, ClassRedirect
	}
	return response.StatusCode, ClassHTTPStatus
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// record stores the attempt's summary on the connection. A failed write is
// logged with IDs only and never fails the job.
func (d *Deliverer) record(ctx context.Context, args queue.CompanionWebhookDeliveryArgs, status int, class string) {
	err := d.Store.RecordCompanionWebhookDelivery(ctx, args.WorkspaceID, args.CompanionID, store.CompanionDeliveryStatus{HTTPStatus: status, ErrorClass: class, At: d.now(), DeliveryID: args.DeliveryID})
	if err != nil {
		d.logf("companion webhook status not recorded: workspace=%s companion_id=%s delivery_id=%s error_class=%s", args.WorkspaceID, args.CompanionID, args.DeliveryID, errorClass(err))
	}
}

// RetryDelay is the bounded exponential backoff between attempts: 10
// seconds doubling to 5 minutes, the dispatch_task arithmetic.
func RetryDelay(attempt int) time.Duration { return queue.DispatchTaskRetryDelay(attempt) }
