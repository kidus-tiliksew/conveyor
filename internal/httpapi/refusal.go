package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// refusalErrorCodeHeader names a typed refusal's code on its REST response,
// for clients that read only headers (feature-refusal-next-step change 1).
const refusalErrorCodeHeader = "X-Conveyor-Error-Code"

// verificationRefusalUnchanged is what a refused verification request leaves
// unchanged (component-verification-service; feature-refusal-next-step).
const verificationRefusalUnchanged = "Conveyor did not accept this verification request."

// verificationOperatorCodes are the verification refusal codes whose remedy
// assigns a person an act, so their next step belongs to the operator. The
// map reads the stable code, never remedy text (req-refusal-next-step AC-1.1;
// DEC-184(2)).
var verificationOperatorCodes = map[string]bool{
	store.VerificationCodeRetryAuthorizationRequired: true,
	store.VerificationCodeOperationHeldByAnotherTask: true,
	store.VerificationCodeOperationBindingMissing:    true,
	store.VerificationCodeOperationOutcomeUnresolved: true,
}

// httpRefusal is a typed refusal as REST and MCP write it: the shared body,
// and for a verification refusal its code, field, rule, and remedy beside the
// shared fields.
type httpRefusal struct {
	body         core.RefusalBody
	verification *store.VerificationRefusal
}

// refusalFromError reads err as a typed refusal. It reports false for nil, a
// store failure, or any error that is not a core.Refusal or a
// store.VerificationRefusal. It also reports false when err's own text does not
// show the refusal, so a wrapper that masks its cause with generic text never
// exposes that cause (req-refusal-next-step AC-1.6; DEC-19; DEC-105(1)).
func refusalFromError(err error) (httpRefusal, bool) {
	if err == nil || errors.Is(err, store.ErrBackendOperation) {
		return httpRefusal{}, false
	}
	text := err.Error()
	var refusal *core.Refusal
	if errors.As(err, &refusal) && strings.Contains(text, refusal.Message) {
		return httpRefusal{body: refusal.Body()}, true
	}
	var verification *store.VerificationRefusal
	if errors.As(err, &verification) && strings.Contains(text, verification.Error()) {
		return httpRefusal{body: verificationRefusalBody(verification), verification: verification}, true
	}
	return httpRefusal{}, false
}

// verificationRefusalBody reads a verification refusal as the shared shape:
// its rule is the message and its remedy is the next step, unchanged. The
// calling agent takes the step unless the code's remedy assigns a person an
// act (feature-refusal-next-step change 1; component-verification-service).
func verificationRefusalBody(v *store.VerificationRefusal) core.RefusalBody {
	message := v.Rule
	if strings.TrimSpace(message) == "" {
		message = v.Error()
	}
	body := core.RefusalBody{Error: v.Code, Message: message, Unchanged: verificationRefusalUnchanged}
	if strings.TrimSpace(v.Remedy) != "" {
		actor := core.RefusalThisAgent
		if verificationOperatorCodes[v.Code] {
			actor = core.RefusalOperator
		}
		body.NextStep = &core.RefusalStep{Actor: actor, Text: v.Remedy}
	}
	// A refusal whose remedy names several actors carries its one applicable
	// step (feature-refusal-next-step change 3).
	if v.Step != nil {
		step := *v.Step
		body.NextStep = &step
	}
	return body
}

// restBody is the REST body: the shared fields, and a verification refusal's
// code, field, rule, and remedy beside them.
func (r httpRefusal) restBody() any {
	if r.verification == nil {
		return r.body
	}
	return struct {
		core.RefusalBody
		Code   string `json:"code"`
		Field  string `json:"field"`
		Rule   string `json:"rule"`
		Remedy string `json:"remedy"`
	}{r.body, r.verification.Code, r.verification.Field, r.verification.Rule, r.verification.Remedy}
}

// toolText is the one MCP text item: the code and message, the field of a
// verification refusal, what did not change, and the next step
// (req-refusal-next-step AC-1.4).
func (r httpRefusal) toolText() string {
	field := ""
	if r.verification != nil {
		field = r.verification.Field
	}
	return r.body.ToolText(field)
}

// writeRefusal answers a typed refusal with status, the shared body, and the
// code in X-Conveyor-Error-Code (DEC-184(2); feature-refusal-next-step
// change 1). The caller keeps the status it answers today.
func writeRefusal(w http.ResponseWriter, status int, refusal httpRefusal) {
	w.Header().Set(refusalErrorCodeHeader, refusal.body.Error)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(refusal.restBody())
}

// writeTypedRefusal answers err with writeRefusal when it is a typed refusal
// and reports whether it did.
func writeTypedRefusal(w http.ResponseWriter, err error, status int) bool {
	refusal, ok := refusalFromError(err)
	if ok {
		writeRefusal(w, status, refusal)
	}
	return ok
}
