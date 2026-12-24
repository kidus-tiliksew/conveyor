package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestSingleStoreInitAndUserIntegration(t *testing.T) {
	raw := os.Getenv("CONVEYOR_TEST_SINGLESTORE_URL")
	if raw == "" {
		t.Skip("CONVEYOR_TEST_SINGLESTORE_URL is unset")
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil || !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatal("CLI fixture requires a SingleStore _test DSN")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	admin := sql.OpenDB(connector)
	t.Cleanup(func() { admin.Close() })
	createDatabase := func(t *testing.T, prefix string) *mysql.Config {
		t.Helper()
		database := fmt.Sprintf("%s_%d_test", prefix, time.Now().UnixNano())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE `"+database+"` PARTITIONS 2"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(store.WithActor(context.Background(), store.SystemActor()), 30*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE `"+database+"`"); err != nil {
				t.Error(err)
			}
		})
		created := cfg.Clone()
		created.DBName = database
		preparationConnector, err := mysql.NewConnector(created)
		if err != nil {
			t.Fatal(err)
		}
		preparation := sql.OpenDB(preparationConnector)
		defer preparation.Close()
		createEvents, err := os.ReadFile("../../docs/sql/events-columnstore/01-create.sql")
		if err == nil {
			_, err = preparation.ExecContext(t.Context(), string(createEvents))
		}
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	t.Setenv("CONVEYOR_API_TOKEN", "singlestore-init-fixture-token")
	t.Setenv(config.LLMAPIKeyEnv, "unused-fixture-key")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	t.Run("PublicOwnerLink", func(t *testing.T) {
		link := createDatabase(t, "cli_link")
		connector, err := mysql.NewConnector(link)
		if err != nil {
			t.Fatal(err)
		}
		direct := sql.OpenDB(connector)
		defer direct.Close()
		assertInitPublicOwnerLink(t, link.FormatDSN(), "singlestore", func(t *testing.T, query string) int {
			t.Helper()
			var count int
			if err := direct.QueryRowContext(t.Context(), query).Scan(&count); err != nil {
				t.Fatal(scrubInitError(err, link.FormatDSN(), ""))
			}
			return count
		})
	})
	cfg = createDatabase(t, "cli_init")
	t.Setenv("CONVEYOR_DATABASE_URL", cfg.FormatDSN())
	// CLI opens report no compression; only conveyord logs the summary
	// once per start (component-runtime invariant 43). The default logger
	// also carries the log package's output.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	answers := initAnswers{Organization: "SingleStore fixture", OperatorName: "Owner", OperatorEmail: "owner@example.test", WorkspaceID: "fresh", WorkspaceName: "Fresh", RepositoryName: "app", RepositoryURL: "https://github.com/example/app", BaseBranch: "main"}
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	var output strings.Builder
	if err = initializeDeployment(store.WithActor(t.Context(), store.SystemActor()), &output, path, answers, nil); err != nil {
		t.Fatal(err)
	}
	first := signInTokenFromOutput(t, output.String())
	if first == "" {
		t.Fatal("init did not issue a sign-in link")
	}
	assertGeneratedConfigHoldsBackendOnly(t, path, "singlestore", cfg.FormatDSN())
	assertNoDatabaseSecret(t, "fresh init output", output.String(), cfg.FormatDSN())
	output.Reset()
	if err = initializeDeployment(store.WithActor(t.Context(), store.SystemActor()), &output, path, answers, nil); err != nil {
		t.Fatal(err)
	}
	if next := signInTokenFromOutput(t, output.String()); next == "" || next == first {
		t.Fatal("init retry did not rotate sign-in link")
	}
	loaded, err := config.LoadDeployment(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Database.Backend != "singlestore" {
		t.Fatal("init persisted the wrong backend")
	}
	assertInitRerunToleratesPaddedURL(t, cfg.FormatDSN(), path, answers)
	// A file in the pre-DEC-56 init shape is accepted on rerun and left
	// unchanged (component-identity-membership).
	legacyPath := filepath.Join(t.TempDir(), "conveyor.yaml")
	legacy := legacyExecutorInitConfig(t, cfg.FormatDSN(), answers)
	if err = os.WriteFile(legacyPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err = initializeDeployment(store.WithActor(t.Context(), store.SystemActor()), &output, legacyPath, answers, nil); err != nil {
		t.Fatalf("rerun over a legacy executor config: %v", err)
	}
	if after, readErr := os.ReadFile(legacyPath); readErr != nil || string(after) != string(legacy) {
		t.Fatalf("legacy config was rewritten: %v", readErr)
	}
	assertLegacyURLNotice(t, output.String(), legacyPath, cfg.FormatDSN())
	legacyToken := signInTokenFromOutput(t, output.String())
	if legacyToken == "" {
		t.Fatal("legacy rerun printed no sign-in link")
	}
	assertInitCollisionsRefused(t, cfg.FormatDSN(), "singlestore", answers, legacyToken)
	command := userCmd()
	output.Reset()
	command.SetOut(&output)
	command.SetArgs([]string{"issue-link", answers.OperatorEmail})
	if err = command.Execute(); err != nil {
		t.Fatal(err)
	}
	if signInTokenFromOutput(t, output.String()) == "" {
		t.Fatal("user issue-link did not open the SingleStore deployment")
	}
	if strings.Contains(strings.ToLower(logs.String()+output.String()), "compression") {
		t.Fatalf("a CLI open reported compression:\n%s%s", logs.String(), output.String())
	}
}
