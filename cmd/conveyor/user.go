package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
	"github.com/spf13/cobra"
)

type signInLinkStore interface {
	signInLinkIssuer
	ReactivateAccount(context.Context, string) (store.AccountStatusResult, error)
	Close()
}

type openSignInLinkStore func(context.Context, string) (signInLinkStore, error)

func userCmd() *cobra.Command {
	return newUserCmd(func(ctx context.Context, databaseURL string) (signInLinkStore, error) {
		return backend.Open(ctx, config.DatabaseForURL(databaseURL))
	})
}

func newUserCmd(openStore openSignInLinkStore) *cobra.Command {
	command := &cobra.Command{Use: "user", Short: "Manage deployment users from the Conveyor host"}
	var publicURL string
	issueLink := &cobra.Command{
		Use:   "issue-link <email>",
		Short: "Issue a fresh sign-in link for an existing account or pending invitation",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			databaseURL := strings.TrimSpace(os.Getenv("CONVEYOR_DATABASE_URL"))
			if databaseURL == "" {
				return errors.New("CONVEYOR_DATABASE_URL is required; set it to the deployment PostgreSQL or SingleStore database and retry")
			}
			signInBase, err := hostSignInBase(givenPublicURL(cmd, &publicURL))
			if err != nil {
				return err
			}
			st, err := openStore(cmd.Context(), databaseURL)
			if err != nil {
				return fmt.Errorf("open deployment database: %w", err)
			}
			defer st.Close()
			if err = issueAndPrintSignInLink(cmd.Context(), cmd.OutOrStdout(), st, args[0], signInBase); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return errors.New("cannot issue sign-in link: no active account or pending invitation has that email")
				}
				return err
			}
			return nil
		},
	}
	addPublicURLFlag(issueLink, &publicURL)
	command.AddCommand(issueLink)
	command.AddCommand(newUserReactivateCmd(openStore))
	return command
}

// newUserReactivateCmd turns an account back on from the server host. Access
// to the deployment database is the authority, so the command needs no
// credential, and it is the only way back for a deactivated administrator.
func newUserReactivateCmd(openStore openSignInLinkStore) *cobra.Command {
	return &cobra.Command{
		Use:   "reactivate <email>",
		Short: "Reactivate a deactivated account, also the instance administrator's",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			databaseURL := strings.TrimSpace(os.Getenv("CONVEYOR_DATABASE_URL"))
			if databaseURL == "" {
				return errors.New("CONVEYOR_DATABASE_URL is required; set it to the deployment PostgreSQL or SingleStore database and retry")
			}
			st, err := openStore(cmd.Context(), databaseURL)
			if err != nil {
				return fmt.Errorf("open deployment database: %w", err)
			}
			defer st.Close()
			result, err := st.ReactivateAccount(store.WithActor(cmd.Context(), store.HostAccountActor()), args[0])
			if errors.Is(err, store.ErrNotFound) {
				return errors.New("cannot reactivate the account: no account has that email")
			}
			if err != nil {
				return fmt.Errorf("reactivate the account: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
}
