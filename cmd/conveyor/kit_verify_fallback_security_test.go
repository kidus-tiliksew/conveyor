package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"golang.org/x/sys/unix"
)

func TestKitFallbackRelayCaseCollisionRefused(t *testing.T) {
	unitCases := []struct {
		name         string
		key          string
		evidenceType string
		payload      string
		want         bool
	}{
		{
			name:         "target fallback then Target decoy",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"target":"fallback","Target":"decoy","method":"fallback_result","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "Target decoy then target fallback",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"Target":"decoy","target":"fallback","method":"fallback_result","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "method fallback_result then Method decoy",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"target":"fallback","method":"fallback_result","Method":"decoy","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "Method decoy then method fallback_result",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"target":"fallback","Method":"decoy","method":"fallback_result","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "both target and method case collision",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"target":"fallback","Target":"decoy","method":"fallback_result","Method":"decoy","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "single case-variant Target and Method",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"Target":"fallback","Method":"fallback_result","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "top-level non-fallback case collision",
			key:          "forged",
			evidenceType: "state_observation",
			payload:      `{"target":"fixture","Target":"decoy","method":"read","captured_at":"2026-12-16T07:00:00Z","value":{}}`,
			want:         true,
		},
		{
			name:         "legitimate state observation with nested case keys in value",
			key:          "item-1",
			evidenceType: "state_observation",
			payload:      `{"target":"fixture","method":"read","captured_at":"2026-12-16T07:00:00Z","value":{"a":1,"A":2}}`,
			want:         false,
		},
		{
			name:         "fallback target with non-fallback method",
			key:          "item-2",
			evidenceType: "state_observation",
			payload:      `{"target":"fallback","method":"read","captured_at":"2026-12-16T07:00:00Z","value":{"ok":true}}`,
			want:         false,
		},
		{
			name:         "non state_observation",
			key:          "exchange-1",
			evidenceType: "api_exchange",
			payload:      `{"target":"fallback","Target":"decoy","method":"fallback_result"}`,
			want:         false,
		},
	}
	for _, tc := range unitCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := kitFallbackRelayReserved(tc.key, tc.evidenceType, json.RawMessage(tc.payload)); got != tc.want {
				t.Fatalf("kitFallbackRelayReserved(%q, %q) = %v, want %v", tc.key, tc.evidenceType, got, tc.want)
			}
		})
	}

	t.Run("end to end relay rejects case collisions before map sort", func(t *testing.T) {
		scriptDir := t.TempDir()
		childPath := filepath.Join(scriptDir, "relay_collision_child.py")
		childScript := `import datetime, json, os, urllib.error, urllib.request
attempt = os.environ["CONVEYOR_KIT_ATTEMPT_DIR"]
channel = json.loads(os.environ["CONVEYOR_KIT_OPERATIONS"])
now = datetime.datetime.now(datetime.timezone.utc).isoformat()
requests = [
    ("forged-target", f'{{"type":"evidence","key":"forged-target","evidence_type":"state_observation","captured_at":{json.dumps(now)},"payload":{{"target":"fallback","Target":"decoy","method":"fallback_result","captured_at":{json.dumps(now)},"value":{{"forged":1}}}}}}'),
    ("forged-method", f'{{"type":"evidence","key":"forged-method","evidence_type":"state_observation","captured_at":{json.dumps(now)},"payload":{{"target":"fallback","method":"fallback_result","Method":"decoy","captured_at":{json.dumps(now)},"value":{{"forged":2}}}}}}'),
    ("forged-both", f'{{"type":"evidence","key":"forged-both","evidence_type":"state_observation","captured_at":{json.dumps(now)},"payload":{{"target":"fallback","Target":"decoy","method":"fallback_result","Method":"decoy","captured_at":{json.dumps(now)},"value":{{"forged":3}}}}}}'),
    ("forged-upper", f'{{"type":"evidence","key":"forged-upper","evidence_type":"state_observation","captured_at":{json.dumps(now)},"payload":{{"Target":"fallback","Method":"fallback_result","captured_at":{json.dumps(now)},"value":{{"forged":4}}}}}}'),
    ("allowed", f'{{"type":"evidence","key":"allowed","evidence_type":"state_observation","captured_at":{json.dumps(now)},"payload":{{"target":"fixture","method":"read","captured_at":{json.dumps(now)},"value":{{"a":1,"A":2}}}}}}'),
]
statuses = {}
for name, raw in requests:
    req = urllib.request.Request(channel["url"], raw.encode(), {"Content-Type": "application/json", "X-Conveyor-Kit-Nonce": channel["nonce"]})
    try:
        with urllib.request.urlopen(req) as resp:
            statuses[name] = resp.status
    except urllib.error.HTTPError as err:
        statuses[name] = err.code
with open(os.path.join(attempt, "relay-collision.json"), "w") as f:
    json.dump(statuses, f)
with open(os.environ["CONVEYOR_FALLBACK_RESULT"], "w") as f:
    f.write('{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"./internal/core","status":"pass","summary":"ok"}]}')
`
		if err := os.WriteFile(childPath, []byte(childScript), 0600); err != nil {
			t.Fatal(err)
		}
		declared := verification.Fallback{Description: "Relay collision child", Argv: []string{"python3", childPath}, Cwd: ".", TimeoutSeconds: 30}
		e := declared.Exercise()
		f := newKitExecutionFixture(t, e)
		subject := core.VerificationSubject{Kind: "fallback", ContractDigest: verification.FallbackDigest(declared)}
		f.snapshot.Attempts[0].Subject = subject
		f.snapshot.Contexts[0].BaselineSHA = kitFallbackBaseline
		f.snapshot.Selections = []store.VerificationSelection{{Subjects: []store.VerificationSubjectContract{{Subject: subject, Contract: e, Fallback: &declared}}}}
		f.v.snapshot = f.snapshot

		attemptRoot := t.TempDir()
		if err := f.v.launch(t.Context(), e, f.v.root, attemptRoot, "run", subject, kitRelayEnvironment(), nil); err != nil || f.outcome != "succeeded" {
			t.Fatalf("launch failed: outcome=%q (%s) err=%v", f.outcome, f.explanation, err)
		}
		raw, err := os.ReadFile(filepath.Join(attemptRoot, "run", "relay-collision.json"))
		if err != nil {
			t.Fatal(err)
		}
		var statuses map[string]int
		if err := json.Unmarshal(raw, &statuses); err != nil {
			t.Fatal(err)
		}
		for _, forged := range []string{"forged-target", "forged-method", "forged-both", "forged-upper"} {
			if statuses[forged] == 200 || statuses[forged] == 0 {
				t.Fatalf("forged relay %s was not refused: %v", forged, statuses)
			}
		}
		if statuses["allowed"] != 200 {
			t.Fatalf("allowed relay failed: %v", statuses)
		}
		keys := map[string]bool{}
		fallbackCount := 0
		for _, record := range f.snapshot.Evidence {
			keys[record.Envelope.SubmissionKey] = true
			if record.Envelope.Type == "state_observation" {
				var p core.StateObservationPayload
				if err := json.Unmarshal(record.Envelope.Payload, &p); err != nil {
					t.Fatal(err)
				}
				if p.Target == core.FallbackResultTarget && p.Method == core.FallbackResultMethod {
					fallbackCount++
				}
			}
		}
		if fallbackCount != 1 || !keys["allowed"] {
			t.Fatalf("unexpected evidence fallbackCount=%d keys=%v", fallbackCount, keys)
		}
		for _, forged := range []string{"forged-target", "forged-method", "forged-both", "forged-upper"} {
			if keys[forged] {
				t.Fatalf("forged key %s recorded in evidence: %v", forged, keys)
			}
		}
	})
}

func TestKitFallbackFailureSentinelAbsentFromOutcomeAndCLI(t *testing.T) {
	sentinels := []string{
		"credential-secret-fixture",
		"sk-AAAAAAAAAAAAAAAAAAAA",
		"user:pass",
		"token=credential-secret-fixture",
		"Bearer fixture-header-secret",
	}
	assertNoSentinel := func(t *testing.T, label, s string) {
		t.Helper()
		for _, sentinel := range sentinels {
			if strings.Contains(s, sentinel) {
				t.Fatalf("%s leaked sentinel %q: %q", label, sentinel, s)
			}
		}
	}

	launchCases := []struct {
		name   string
		result string
	}{
		{
			name:   "duplicate json key with exact secret",
			result: `{"schema_version":1,"credential-secret-fixture":1,"credential-secret-fixture":2,"skip_reason":null,"items":[{"kind":"suite","id":"a","status":"pass","summary":""}]}`,
		},
		{
			name:   "duplicate json key with pattern secret",
			result: `{"schema_version":1,"sk-AAAAAAAAAAAAAAAAAAAA":1,"sk-AAAAAAAAAAAAAAAAAAAA":2,"skip_reason":null,"items":[{"kind":"suite","id":"a","status":"pass","summary":""}]}`,
		},
		{
			name:   "duplicate item id with exact secret",
			result: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "credential-secret-fixture", "credential-secret-fixture"),
		},
		{
			name:   "duplicate item id with pattern secret",
			result: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "sk-AAAAAAAAAAAAAAAAAAAA", "sk-AAAAAAAAAAAAAAAAAAAA"),
		},
		{
			name:   "duplicate item id with credentialed url",
			result: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "https://user:pass@example.invalid/cb?token=credential-secret-fixture", "https://user:pass@example.invalid/cb?token=credential-secret-fixture"),
		},
		{
			name:   "distinct secrets collapse after redaction",
			result: fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""},{"kind":"suite","id":%q,"status":"fail","summary":""}]}`, "sk-AAAAAAAAAAAAAAAAAAAA", "sk-BBBBBBBBBBBBBBBBBBBB"),
		},
	}
	for _, tc := range launchCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKitFallbackFixture(t, 30)
			err := f.launch(t, t.Context(), t.TempDir(), map[string]any{"result": tc.result})
			if f.outcome != "blocked" {
				t.Fatalf("outcome=%q (%q), want blocked", f.outcome, f.explanation)
			}
			if err == nil {
				t.Fatal("expected CLI launch error")
			}
			assertNoSentinel(t, "outcome explanation", f.explanation)
			assertNoSentinel(t, "CLI error", err.Error())
			assertNoSentinel(t, "CLI output", f.output.String())
			evidence, _ := json.Marshal(f.snapshot.Evidence)
			assertNoSentinel(t, "evidence", string(evidence))
		})
	}

	t.Run("readFallbackResult sanitizes and redacts failure paths and preserves size sentinel", func(t *testing.T) {
		f := newKitFallbackFixture(t, 30)
		captured := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)

		if got := f.v.sanitizeFallbackFailure(core.FallbackResultTooLarge); got != core.FallbackResultTooLarge {
			t.Fatalf("size sentinel changed: %q", got)
		}

		// Simulate a failure containing exact, pattern, URL, header, and control characters.
		res := f.v.fallbackInvalid("bad https://user:pass@example.invalid/cb?token=credential-secret-fixture\nAuthorization: Bearer fixture-header-secret sk-AAAAAAAAAAAAAAAAAAAA credential-secret-fixture")
		state, explanation := kitFallbackOutcome(res)
		cliErr := fmt.Errorf("exercise %s: %s %s", f.e.ID, state, explanation)
		if state != "blocked" {
			t.Fatalf("state=%q, want blocked", state)
		}
		assertNoSentinel(t, "outcome explanation", explanation)
		assertNoSentinel(t, "CLI error", cliErr.Error())
		if strings.ContainsAny(explanation, "\r\n") {
			t.Fatalf("control character remained in explanation: %q", explanation)
		}

		// Trigger an evidenceBatch error inside readFallbackResult (invalid environment target)
		// alongside a secret in the payload, and verify readFallbackResult blocks cleanly without leaking.
		dir := t.TempDir()
		payload := fmt.Sprintf(`{"schema_version":1,"skip_reason":null,"items":[{"kind":"suite","id":%q,"status":"pass","summary":""}]}`, "credential-secret-fixture")
		if err := os.WriteFile(filepath.Join(dir, core.FallbackResultFile), []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		badEnv := kitRelayEnvironment()
		badEnv.Target = ""
		r := f.v.readFallbackResult(fd, "run", f.subject, badEnv, captured)
		if r.failure == "" {
			t.Fatal("expected readFallbackResult failure for invalid environment")
		}
		state, explanation = kitFallbackOutcome(r)
		cliErr = fmt.Errorf("exercise %s: %s %s", f.e.ID, state, explanation)
		assertNoSentinel(t, "readFallbackResult outcome explanation", explanation)
		assertNoSentinel(t, "readFallbackResult CLI error", cliErr.Error())
	})
}

func TestKitFallbackApprovedCredentialsOnSpoolAndRecovery(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	const secret = "apricot"
	const later = "plum"
	t.Setenv("CONVEYOR_KIT_SECRET_FRUIT", secret)
	for name, result := range map[string]string{
		"summary": strings.Replace(kitFallbackPassing, `"ok"`, `"observed apricot and plum"`, 1),
		"skip":    strings.Replace(kitFallbackSkip, "no Go file changed", "observed apricot and plum", 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newKitFallbackRecoveryFixture(t)
			mode := map[string]any{"result": result, "forbidden_handle": "CONVEYOR_KIT_SECRET_FRUIT"}
			if err := os.WriteFile(f.modePath, core.JSONPayload(mode), 0600); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			subject := f.snapshot.Selections[0].Subjects[0]
			f.evidenceUnavailable = true
			first := f.v.run(t.Context(), subject, root)
			if first == nil || !strings.Contains(first.Error(), "retained") {
				t.Fatalf("expected retained evidence: %v", first)
			}
			spool := filepath.Join(root, "run", "spool")
			entries, err := os.ReadDir(spool)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, entry := range entries {
				data, err := os.ReadFile(filepath.Join(spool, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), secret) {
					t.Fatal("approved credential reached the spool")
				}
				found = found || strings.Contains(string(data), "observed [REDACTED:exact] and plum")
			}
			if !found {
				t.Fatal("missing sanitized fallback result in spool")
			}

			// A newly approved value proves replay protects even older records.
			t.Setenv("CONVEYOR_KIT_SECRET_SECOND", later)
			f.evidenceUnavailable = false
			f.v.snapshot = f.snapshot
			f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
			retry := f.v.run(t.Context(), subject, root)
			if retry == nil || f.starts != 1 {
				t.Fatalf("expected recovery without relaunch: starts=%d err=%v", f.starts, retry)
			}
			evidence := string(core.JSONPayload(f.snapshot.Evidence))
			if !strings.Contains(evidence, "observed [REDACTED:exact] and [REDACTED:exact]") {
				t.Fatal("missing sanitized result after recovery")
			}
			output := f.output.String() + first.Error() + retry.Error() + evidence
			if strings.Contains(output, secret) || strings.Contains(output, later) {
				t.Fatal("approved credential reached output or uploaded evidence")
			}
		})
	}
}

func TestKitFallbackSizeRefusalMarkerFIFO(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	runBounded := func(t *testing.T, fn func(context.Context) error) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- fn(ctx)
		}()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			t.Fatalf("size refusal hung on FIFO: %v", ctx.Err())
			return nil
		}
	}

	for _, tc := range []struct {
		name       string
		openReader bool
		replay     bool
	}{
		{name: "without reader"},
		{name: "with open reader", openReader: true},
		{name: "replay without reader", replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKitFallbackRecoveryFixture(t)
			if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": kitFallbackPassing}), 0600); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			subject := f.snapshot.Selections[0].Subjects[0]
			markerPath := filepath.Join(root, "run", kitFallbackRefusalFile)

			if tc.replay {
				f.evidenceUnavailable = true
				if err := f.v.run(t.Context(), subject, root); err == nil || !strings.Contains(err.Error(), "retained") {
					t.Fatalf("initial transport failure: %v", err)
				}
				f.evidenceUnavailable = false
				if err := unix.Mkfifo(markerPath, 0600); err != nil {
					t.Fatal(err)
				}
				f.onEvidence = func() {
					if f.uploads > 0 {
						f.evidenceActor = strings.Repeat("a", core.MaxVerificationEvidenceBytes)
					}
				}
			} else {
				var once sync.Once
				f.onEvidence = func() {
					if f.uploads == 0 {
						return
					}
					f.evidenceActor = strings.Repeat("a", core.MaxVerificationEvidenceBytes)
					once.Do(func() {
						if err := unix.Mkfifo(markerPath, 0600); err != nil {
							t.Errorf("mkfifo: %v", err)
							return
						}
						if tc.openReader {
							reader, err := os.OpenFile(markerPath, os.O_RDONLY|unix.O_NONBLOCK, 0)
							if err != nil {
								t.Errorf("open fifo reader: %v", err)
								return
							}
							t.Cleanup(func() { _ = reader.Close() })
						}
					})
				}
			}

			f.v.snapshot = f.snapshot
			f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
			err := runBounded(t, func(ctx context.Context) error {
				return f.v.run(ctx, subject, root)
			})
			want := "retain fallback result refusal"
			if tc.replay {
				want = "not a regular file"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected marker refusal error, got: %v", err)
			}
			if tc.openReader && !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected regular-file check failure, got: %v", err)
			}
			if f.starts != 1 || f.outcome != "" {
				t.Fatalf("starts=%d outcome=%q, want 1 and empty", f.starts, f.outcome)
			}
			batchPath := filepath.Join(root, "run", "spool", core.FallbackResultKey+".json")
			if _, statErr := os.Stat(batchPath); statErr != nil {
				t.Fatalf("spooled batch was not preserved on refusal: %v", statErr)
			}
		})
	}
}

func wrapFallbackEvidenceServer(t *testing.T, f *kitFallbackFixture, drop func(workorder.VerificationEvidenceRequest) bool) (*[]string, *[]string, func(string, string)) {
	t.Helper()
	return wrapEvidenceServer(t, f.kitExecutionFixture, drop)
}

func wrapEvidenceServer(t *testing.T, f *kitExecutionFixture, drop func(workorder.VerificationEvidenceRequest) bool) (*[]string, *[]string, func(string, string)) {
	t.Helper()
	upstream := f.v.rpc.client.base
	var mu sync.Mutex
	var submittedKeys, submittedBodies []string
	accepted := map[string]string{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var rpcReq struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		var evReq workorder.VerificationEvidenceRequest
		isEvidence := json.Unmarshal(body, &rpcReq) == nil && rpcReq.Params.Name == "submit_verification_evidence"
		var digestKey, digest string
		var shouldDrop, alreadyAccepted bool
		if isEvidence {
			if err := json.Unmarshal(rpcReq.Params.Arguments, &evReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			digestKey = evReq.RunID + ":" + evReq.SubmissionKey
			var normalized []json.RawMessage
			for _, raw := range evReq.Evidence {
				var item core.VerificationEvidence
				if err := json.Unmarshal(raw, &item); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				canon, ok := canonicalEvidenceForMatch(item)
				if !ok {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				normalized = append(normalized, canon)
			}
			digest = fmt.Sprintf("%x", sha256.Sum256(core.JSONPayload(normalized)))
			mu.Lock()
			submittedKeys = append(submittedKeys, evReq.SubmissionKey)
			submittedBodies = append(submittedBodies, string(rpcReq.Params.Arguments))
			prior, exists := accepted[digestKey]
			shouldDrop = drop != nil && drop(evReq)
			alreadyAccepted = exists && prior == digest
			mu.Unlock()
			if exists && prior != digest {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("verification transition or retry conflict"))
				return
			}
			if alreadyAccepted {
				if shouldDrop {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				receipt, _ := json.Marshal(store.VerificationReceipt{ID: "evidence"})
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": false, "content": []map[string]string{{"type": "text", "text": string(receipt)}}}})
				return
			}
		}
		forward, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		forward.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(forward)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if isEvidence && resp.StatusCode == http.StatusOK && !bytes.Contains(respBody, []byte(`"isError":true`)) {
			mu.Lock()
			accepted[digestKey] = digest
			mu.Unlock()
			if shouldDrop {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}))
	t.Cleanup(proxy.Close)
	f.v.rpc.client.base = proxy.URL
	setAccepted := func(key, value string) {
		mu.Lock()
		defer mu.Unlock()
		accepted[key] = value
	}
	return &submittedKeys, &submittedBodies, setAccepted
}

func TestKitFallbackRecoveryReconcilesLostResponseAndPreservesConflict(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	const secret = "apricot"
	const later = "plum"
	result := strings.Replace(kitFallbackPassing, `"ok"`, `"observed apricot and plum"`, 1)

	t.Run("reconciles accepted batch after lost response when new credential changes digest", func(t *testing.T) {
		t.Setenv("CONVEYOR_KIT_SECRET_FRUIT", secret)
		f := newKitFallbackRecoveryFixture(t)
		if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": result}), 0600); err != nil {
			t.Fatal(err)
		}
		dropFallback := true
		submittedKeys, _, _ := wrapFallbackEvidenceServer(t, f, func(req workorder.VerificationEvidenceRequest) bool {
			return dropFallback && req.SubmissionKey == core.FallbackResultKey
		})
		root := t.TempDir()
		subject := f.snapshot.Selections[0].Subjects[0]
		first := f.v.run(t.Context(), subject, root)
		if first == nil || !strings.Contains(first.Error(), "retained") {
			t.Fatalf("expected retained evidence after lost response: %v", first)
		}
		if f.starts != 1 || len(f.snapshot.Evidence) != 2 {
			t.Fatalf("starts=%d evidence=%d, want 1 and 2", f.starts, len(f.snapshot.Evidence))
		}

		dropFallback = false
		*submittedKeys = nil
		t.Setenv("CONVEYOR_KIT_SECRET_SECOND", later)
		f.v.snapshot = f.snapshot
		f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
		retry := f.v.run(t.Context(), subject, root)
		if retry == nil || !strings.Contains(retry.Error(), "already exists") {
			t.Fatalf("expected non-relaunch replay status, got: %v", retry)
		}
		if f.starts != 1 {
			t.Fatalf("expected no second launch, got starts=%d", f.starts)
		}
		if len(*submittedKeys) != 0 {
			t.Fatalf("expected proven match to reconcile before resubmission, got submissions=%v", *submittedKeys)
		}
		entries, err := os.ReadDir(filepath.Join(root, "run", "spool"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("spool not empty after reconciliation: entries=%v err=%v", entries, err)
		}
	})

	t.Run("redacts uncommitted evidence with current credentials alongside reconciled batch", func(t *testing.T) {
		t.Setenv("CONVEYOR_KIT_SECRET_FRUIT", secret)
		f := newKitFallbackRecoveryFixture(t)
		if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": result}), 0600); err != nil {
			t.Fatal(err)
		}
		dropExecution := true
		submittedKeys, submittedBodies, _ := wrapFallbackEvidenceServer(t, f, func(req workorder.VerificationEvidenceRequest) bool {
			return dropExecution && req.SubmissionKey == "execution"
		})
		f.onEvidence = func() {
			if f.uploads > 0 {
				f.evidenceUnavailable = true
			}
		}
		root := t.TempDir()
		subject := f.snapshot.Selections[0].Subjects[0]
		first := f.v.run(t.Context(), subject, root)
		if first == nil || !strings.Contains(first.Error(), "retained") {
			t.Fatalf("expected retained evidence: %v", first)
		}
		if f.starts != 1 || len(f.snapshot.Evidence) != 1 {
			t.Fatalf("starts=%d evidence=%d, want 1 and 1", f.starts, len(f.snapshot.Evidence))
		}

		dropExecution = false
		f.evidenceUnavailable = false
		f.onEvidence = nil
		*submittedKeys = nil
		*submittedBodies = nil
		t.Setenv("CONVEYOR_KIT_SECRET_SECOND", later)
		f.v.snapshot = f.snapshot
		f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
		retry := f.v.run(t.Context(), subject, root)
		if retry == nil || !strings.Contains(retry.Error(), "already exists") {
			t.Fatalf("expected non-relaunch replay status, got: %v", retry)
		}
		if f.starts != 1 {
			t.Fatalf("expected no second launch, got starts=%d", f.starts)
		}
		if !slices.Equal(*submittedKeys, []string{core.FallbackResultKey}) {
			t.Fatalf("submissions=%v, want only uncommitted %s", *submittedKeys, core.FallbackResultKey)
		}
		if len(*submittedBodies) != 1 || strings.Contains((*submittedBodies)[0], later) {
			t.Fatalf("uncommitted evidence leaked new credential in request: %v", *submittedBodies)
		}
		evidence := string(core.JSONPayload(f.snapshot.Evidence))
		if !strings.Contains(evidence, "observed [REDACTED:exact] and [REDACTED:exact]") || strings.Contains(evidence, later) {
			t.Fatalf("uncommitted evidence not redacted with current credentials: %s", evidence)
		}
		entries, err := os.ReadDir(filepath.Join(root, "run", "spool"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("spool not empty after recovery: entries=%v err=%v", entries, err)
		}
	})

	t.Run("preserves conflict when server record has different content", func(t *testing.T) {
		t.Setenv("CONVEYOR_KIT_SECRET_FRUIT", secret)
		f := newKitFallbackRecoveryFixture(t)
		if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": result}), 0600); err != nil {
			t.Fatal(err)
		}
		submittedKeys, submittedBodies, setAccepted := wrapFallbackEvidenceServer(t, f, nil)
		f.onEvidence = func() {
			if f.uploads > 0 {
				f.evidenceUnavailable = true
			}
		}
		root := t.TempDir()
		subject := f.snapshot.Selections[0].Subjects[0]
		first := f.v.run(t.Context(), subject, root)
		if first == nil || !strings.Contains(first.Error(), "retained") {
			t.Fatalf("expected retained evidence: %v", first)
		}

		batchPath := filepath.Join(root, "run", "spool", core.FallbackResultKey+".json")
		rawBatch, err := os.ReadFile(batchPath)
		if err != nil {
			t.Fatal(err)
		}
		var req workorder.VerificationEvidenceRequest
		if err := json.Unmarshal(rawBatch, &req); err != nil || len(req.Evidence) != 1 {
			t.Fatalf("spooled batch: %v", err)
		}
		var different core.VerificationEvidence
		if err := json.Unmarshal(req.Evidence[0], &different); err != nil {
			t.Fatal(err)
		}
		different.SubmittedBy = "worker:test"
		different.Payload = json.RawMessage(strings.Replace(string(different.Payload), later, "cherry", 1))
		f.snapshot.Evidence = append(f.snapshot.Evidence, store.VerificationEvidenceRecord{Envelope: different})
		setAccepted("run:"+core.FallbackResultKey, "different-content-digest")

		f.evidenceUnavailable = false
		f.onEvidence = nil
		*submittedKeys = nil
		*submittedBodies = nil
		t.Setenv("CONVEYOR_KIT_SECRET_SECOND", later)
		f.v.snapshot = f.snapshot
		f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
		retry := f.v.run(t.Context(), subject, root)
		if retry == nil || !strings.Contains(retry.Error(), "409") {
			t.Fatalf("expected preserved 409 conflict, got: %v", retry)
		}
		if f.starts != 1 {
			t.Fatalf("expected no second launch, got starts=%d", f.starts)
		}
		if !slices.Equal(*submittedKeys, []string{core.FallbackResultKey}) {
			t.Fatalf("expected conflicting batch to reach server check, got submissions=%v", *submittedKeys)
		}
		if len(*submittedBodies) != 1 || strings.Contains((*submittedBodies)[0], later) {
			t.Fatalf("conflicting resubmission leaked new credential: %v", *submittedBodies)
		}
		if _, statErr := os.Stat(batchPath); statErr != nil {
			t.Fatalf("conflicting spooled batch was removed: %v", statErr)
		}
	})

	for _, kind := range []string{"ordinary", "kit"} {
		for _, mismatch := range []bool{false, true} {
			name := kind + " accepted"
			if mismatch {
				name = kind + " conflicting content"
			}
			t.Run(name, func(t *testing.T) {
				t.Setenv("CONVEYOR_KIT_SECRET_SECOND", "")
				var f *kitExecutionFixture
				var subject store.VerificationSubjectContract
				var h toolchainHost
				if kind == "kit" {
					h = newToolchainHost(t)
					h.observed = filepath.Join(h.observed, later)
					if err := os.Mkdir(h.observed, 0o700); err != nil {
						t.Fatal(err)
					}
					f, subject = newToolchainKitFixture(t, h)
				} else {
					e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"echo", later}, Cwd: ".", TimeoutSeconds: 20}
					f = newKitExecutionFixture(t, e)
					subject = store.VerificationSubjectContract{
						Subject:  core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
						Contract: e,
					}
				}
				f.snapshot.Attempts = nil
				f.v.snapshot = f.snapshot
				drop := true
				keys, bodies, _ := wrapEvidenceServer(t, f, func(req workorder.VerificationEvidenceRequest) bool {
					return drop && req.SubmissionKey == "execution"
				})
				if kind == "kit" {
					toolchainSubject(f, []config.VerificationToolchain{h.record(f.v.rpc.client.base)})
				}
				root := t.TempDir()
				first := f.v.run(t.Context(), subject, root)
				if first == nil || !strings.Contains(first.Error(), "retained") || len(f.snapshot.Evidence) != 1 {
					t.Fatalf("expected accepted evidence with lost reply: %v, records=%d", first, len(f.snapshot.Evidence))
				}
				env := &f.snapshot.Evidence[0].Envelope
				if !strings.Contains(string(env.Payload), later) {
					t.Fatal("execution did not record the future credential")
				}
				if mismatch {
					env.Payload = json.RawMessage(strings.Replace(string(env.Payload), later, "cherry", 1))
				}
				drop = false
				*keys, *bodies = nil, nil
				t.Setenv("CONVEYOR_KIT_SECRET_SECOND", later)
				f.v.snapshot = f.snapshot
				f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
				retry := f.v.run(t.Context(), subject, root)
				if f.starts != 1 {
					t.Fatalf("starts=%d, want one", f.starts)
				}
				spool := filepath.Join(root, "run", "spool")
				if mismatch {
					if retry == nil || !strings.Contains(retry.Error(), "409") || !slices.Equal(*keys, []string{"execution"}) || strings.Contains((*bodies)[0], later) {
						t.Fatalf("expected redacted retry and conflict, got %v, submissions=%v", retry, *keys)
					}
					if _, err := os.Stat(filepath.Join(spool, "execution.json")); err != nil {
						t.Fatalf("conflicting batch not retained: %v", err)
					}
					return
				}
				if retry == nil || !strings.Contains(retry.Error(), "already exists") || len(*keys) != 0 {
					t.Fatalf("expected reconciliation without upload, got %v, submissions=%v", retry, *keys)
				}
				if entries, err := os.ReadDir(spool); err != nil || len(entries) != 0 {
					t.Fatalf("spool not empty: %v, %v", entries, err)
				}
			})
		}
	}
}
