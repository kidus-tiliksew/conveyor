package main

// conveyor mail test sends one test email through the server's configured
// outbound mail provider with POST /v1/mail/test (req-outbound-email AC-4.2;
// component-email-delivery Public surfaces). Only the deployment owner can
// use it. The command prints the provider and message ID, or the failure
// class and the safe reason that the server returns.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

const mailTestPath = "/v1/mail/test"

func mailCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "mail",
		Short: "Check outbound email",
		Long:  "Check the outbound email delivery of the Conveyor server. Only the deployment owner can use these commands.",
	}
	command.AddCommand(&cobra.Command{
		Use:   "test <email>",
		Short: "Send one test email",
		Long:  "Send one test email to <email> through the mail provider that conveyord uses. The command prints the provider and the message ID.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			receipt, err := newClient().sendTestMail(args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Sent a test email through %s. Message ID: %s\n", receipt.Provider, receipt.MessageID)
			return err
		},
	})
	return command
}

type mailTestReceipt struct {
	Provider  string `json:"provider"`
	MessageID string `json:"message_id"`
}

// mailTestFailure is the error body of POST /v1/mail/test.
type mailTestFailure struct {
	Error          string `json:"error"`
	Classification string `json:"classification"`
	Message        string `json:"message"`
}

func (c *client) sendTestMail(to string) (mailTestReceipt, error) {
	if c.configErr == nil && c.token == "" {
		return mailTestReceipt{}, fmt.Errorf("a credential is required for the mail test; run `conveyor auth login`")
	}
	payload, err := json.Marshal(map[string]string{"to": to})
	if err != nil {
		return mailTestReceipt{}, err
	}
	var receipt mailTestReceipt
	err = c.do(http.MethodPost, mailTestPath, payload, &receipt)
	var status *apiStatusError
	if errors.As(err, &status) {
		return mailTestReceipt{}, mailTestError(status)
	}
	return receipt, err
}

// mailTestError turns a refused request into a message for the owner. The
// server's body is safe: it names no credential, link, or provider reply.
func mailTestError(status *apiStatusError) error {
	var failure mailTestFailure
	if start := strings.Index(status.message, "{"); start >= 0 {
		_ = json.Unmarshal([]byte(status.message[start:]), &failure)
	}
	switch {
	case status.Status == http.StatusBadGateway && failure.Error == "mail_delivery_failed":
		return fmt.Errorf("the test email failed with a %s error: %s", failure.Classification, failure.Message)
	case status.Status == http.StatusBadRequest && failure.Error == "mail_not_configured":
		return errors.New("outbound email is not configured on the server. Set the mail settings in the conveyord environment and restart conveyord")
	case status.Status == http.StatusNotFound:
		return errors.New("the mail test is not available. Only the deployment owner can send a test email")
	default:
		return status
	}
}
