package httpapi

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/mailer"
)

// maxMailTestBody bounds the POST /v1/mail/test request body.
const maxMailTestBody = 4 << 10

// sendTestMail answers POST /v1/mail/test for the deployment owner
// (req-outbound-email AC-4.2; component-email-delivery Public surfaces).
// requireInstanceAdministration admits the caller before this handler reads
// the body or checks the sender. The handler sends one fixed message
// synchronously and reports the receipt, or the class and safe reason of
// the failure.
func (s *Server) sendTestMail(w http.ResponseWriter, r *http.Request) {
	if !s.MailConfigured() {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "mail_not_configured",
			"message": "Outbound email is not configured. Set the mail settings in the conveyord environment and restart conveyord.",
		})
		return
	}
	// The whole body is read and checked before any send: a body over the
	// bound answers 413, whether its length is declared or not, and trailing
	// data after the JSON object answers 422 (component-http-api invariant
	// 17; DEC-105(3)).
	var request struct {
		To string `json:"to"`
	}
	if err := decodeStrictBoundedJSON(w, r, maxMailTestBody, &request); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error":   "body_too_large",
				"message": fmt.Sprintf("The request body must be at most %d bytes.", maxMailTestBody),
			})
			return
		}
		writeValidationError(w, "to", errors.New("must be one JSON object with only a to field"))
		return
	}
	// Line breaks are checked before trimming, so an edge line break is
	// refused rather than trimmed away.
	to := strings.TrimSpace(request.To)
	if address, err := mail.ParseAddress(to); err != nil || address.Address != to || strings.ContainsAny(request.To, "\r\n") {
		writeValidationError(w, "to", errors.New("must be one valid email address"))
		return
	}
	receipt, err := s.MailSender.Send(r.Context(), mailer.Message{
		To:      to,
		Subject: "Conveyor test email",
		Text:    "This is a test email from Conveyor. Outbound email delivery works.\r\n",
	})
	if err != nil {
		classification := "permanent"
		if mailer.IsTransient(err) {
			classification = "transient"
		}
		message := safeMailError(err)
		log.Printf("mail test: %s", message)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":          "mail_delivery_failed",
			"classification": classification,
			"message":        message,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"provider": receipt.Provider, "message_id": receipt.MessageID})
}

// safeMailError returns the text of the classified send error that err
// wraps. That text names no credential, address, link, or provider reply.
// Any other error gets a fixed text, because its own text is not known to be
// safe (req-outbound-email AC-2.3).
func safeMailError(err error) string {
	var sendErr *mailer.SendError
	if errors.As(err, &sendErr) {
		return sendErr.Error()
	}
	return "mail delivery failed for a reason that is not classified"
}
