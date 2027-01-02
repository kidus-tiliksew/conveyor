package main

// `conveyor reference push` and the reference document client that it shares
// with the references layer of `conveyor plan push`. A reference document is
// informative background: it publishes at once, with no inbox proposal, and it
// sets no rule for tasks.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

// referenceContentType is the media type that every command-line publication
// sends. The server checks the filename extension and the text as well.
const referenceContentType = "text/markdown"

func referenceCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "reference",
		Short: "Publish workspace reference documents",
		Long: "Publish workspace reference documents. A reference document is background only and sets no rule for tasks.\n" +
			"Conveyor stores each version at once, with no inbox proposal. Use your personal credential outside a work order.",
	}
	command.AddCommand(referencePushCmd())
	return command
}

func referencePushCmd() *cobra.Command {
	var file, name, documentID string
	command := &cobra.Command{
		Use:   "push --file PATH (--name NAME | --document-id ID)",
		Short: "Publish a Markdown file as a new reference document or a new version",
		Long: "Publish a Markdown file of at most 2 MiB as a workspace reference document.\n" +
			"--name creates a new document. --document-id adds a new version to an existing document. Send exactly one of them.\n" +
			"When CONVEYOR_WORK_ORDER_ID and CONVEYOR_SESSION_ID are set, the command sends both, and Conveyor refuses the push while that claim is live.\n" +
			"The command prints the document ID and version.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReferencePush(cmd.Context(), newPlanAPI(), file, name, documentID, cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&file, "file", "", "Markdown file to publish (.md or .markdown)")
	command.Flags().StringVar(&name, "name", "", "name of a new reference document")
	command.Flags().StringVar(&documentID, "document-id", "", "reference document that gets a new version")
	_ = command.MarkFlagRequired("file")
	return command
}

// runReferencePush checks the flags and the claim environment before it reads
// the file or sends a request, then publishes through the shared client.
func runReferencePush(ctx context.Context, api *planAPI, file, name, documentID string, out io.Writer) error {
	if (name == "") == (documentID == "") {
		return errors.New("reference push: send exactly one of --name and --document-id; nothing published")
	}
	claim, err := referenceClaimFromEnv()
	if err != nil {
		return fmt.Errorf("reference push: %w; nothing published", err)
	}
	content, err := readReferenceFile(file, core.MaxReferenceDocumentBytes)
	if err != nil {
		return fmt.Errorf("reference push: %w; nothing published", err)
	}
	result, err := api.publishReference(ctx, referencePublishRequest{
		Name:       name,
		DocumentID: documentID,
		Filename:   filepath.Base(file),
		Content:    content,
		Claim:      claim,
	})
	if err != nil {
		return fmt.Errorf("reference push: %w", err)
	}
	_, err = fmt.Fprintf(out, "published reference document %s version %d\n", result.DocumentID, result.Version)
	return err
}

// referenceClaim is the work order claim that a publication names. The
// command line reads it from the environment that a claimed session sets.
type referenceClaim struct {
	WorkOrderID string
	SessionID   string
}

func (c referenceClaim) named() bool { return c.WorkOrderID != "" }

// referenceClaimFromEnv reads CONVEYOR_WORK_ORDER_ID and CONVEYOR_SESSION_ID.
// One without the other is refused here, before any request, because the
// server cannot judge half a claim.
func referenceClaimFromEnv() (referenceClaim, error) {
	claim := referenceClaim{WorkOrderID: strings.TrimSpace(os.Getenv("CONVEYOR_WORK_ORDER_ID")), SessionID: strings.TrimSpace(os.Getenv("CONVEYOR_SESSION_ID"))}
	if (claim.WorkOrderID == "") != (claim.SessionID == "") {
		return referenceClaim{}, errors.New("CONVEYOR_WORK_ORDER_ID and CONVEYOR_SESSION_ID must both be set or both be unset")
	}
	return claim, nil
}

// readReferenceFile reads at most limit bytes of path. A longer file is
// refused without reading the rest, so a huge file never fills memory.
func readReferenceFile(path string, limit int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(content) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return content, nil
}

// referencePublishRequest is one publication. Name selects a create and
// DocumentID a new version. BaseVersion, when positive, makes the server
// append only onto that exact version.
type referencePublishRequest struct {
	Name        string
	DocumentID  string
	BaseVersion int
	Filename    string
	Content     []byte
	Claim       referenceClaim
}

// referencePublishResult is the stored identity of one publication.
type referencePublishResult struct {
	DocumentID        string
	Version           int
	SupersedesVersion int
}

// path is the existing route that the request posts to. The document ID is
// escaped as one path segment.
func (r referencePublishRequest) path() string {
	if r.DocumentID != "" {
		return "/v1/reference-documents/" + planEscape(r.DocumentID) + "/versions"
	}
	return "/v1/reference-documents"
}

// referenceMultipart builds the form. Each call builds the claim fields again,
// so a retry sends the same claim as the first attempt.
func referenceMultipart(request referencePublishRequest) (planMultipartBody, error) {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	fields := [][2]string{}
	if request.DocumentID == "" {
		fields = append(fields, [2]string{"name", request.Name})
	}
	if request.BaseVersion > 0 {
		fields = append(fields, [2]string{"base_version", strconv.Itoa(request.BaseVersion)})
	}
	if request.Claim.named() {
		fields = append(fields, [2]string{"work_order_id", request.Claim.WorkOrderID}, [2]string{"session_id", request.Claim.SessionID})
	}
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return planMultipartBody{}, err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipartFileDisposition(request.Filename))
	header.Set("Content-Type", referenceContentType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return planMultipartBody{}, err
	}
	if _, err = part.Write(request.Content); err != nil {
		return planMultipartBody{}, err
	}
	if err = writer.Close(); err != nil {
		return planMultipartBody{}, err
	}
	return planMultipartBody{contentType: writer.FormDataContentType(), body: buffer.Bytes()}, nil
}

// multipartFileDisposition names the file part, escaping quotes and
// backslashes as mime/multipart does.
func multipartFileDisposition(filename string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filename)
	return `form-data; name="file"; filename="` + escaped + `"`
}

// publishReference posts one publication through the existing multipart
// routes and reads back the stored identity.
func (a *planAPI) publishReference(ctx context.Context, request referencePublishRequest) (referencePublishResult, error) {
	form, err := referenceMultipart(request)
	if err != nil {
		return referencePublishResult{}, err
	}
	if request.DocumentID == "" {
		var created struct {
			Version core.ReferenceDocumentVersion `json:"version"`
		}
		if err = a.send(ctx, http.MethodPost, request.path(), form.contentType, form.body, &created); err != nil {
			return referencePublishResult{}, err
		}
		return referencePublishResult{DocumentID: created.Version.DocumentID, Version: created.Version.Version}, nil
	}
	var version core.ReferenceDocumentVersion
	if err = a.send(ctx, http.MethodPost, request.path(), form.contentType, form.body, &version); err != nil {
		return referencePublishResult{}, err
	}
	return referencePublishResult{DocumentID: version.DocumentID, Version: version.Version, SupersedesVersion: version.SupersedesVersion}, nil
}

// liveReferenceDocuments reads every live reference document of the
// workspace. Draft push reads this list through the client only, so an indexed
// lookup can replace the list read without a change to the command.
func (a *planAPI) liveReferenceDocuments(ctx context.Context) ([]core.ReferenceDocument, error) {
	return readPlanCorpusPages(ctx, a, "/v1/reference-documents", func(document core.ReferenceDocument) string { return document.ID })
}

// referenceVersion pages a document's history until it finds version, and
// stops there. found is false when the history ends first or the document is
// missing.
func (a *planAPI) referenceVersion(ctx context.Context, documentID string, version int) (core.ReferenceDocumentVersion, bool, error) {
	offset := 0
	for range planCorpusRequestLimit {
		path := fmt.Sprintf("/v1/reference-documents/%s/versions?limit=%d&offset=%d", planEscape(documentID), planCorpusPageLimit, offset)
		var rows []core.ReferenceDocumentVersion
		header, err := a.exchange(ctx, http.MethodGet, path, "", nil, nil, &rows)
		if found, readErr := planFound(err); readErr != nil || !found {
			return core.ReferenceDocumentVersion{}, false, readErr
		}
		for _, row := range rows {
			if row.Version == version {
				return row, true, nil
			}
		}
		total, convErr := strconv.Atoi(header.Get("X-Conveyor-Total"))
		offset += len(rows)
		if len(rows) == 0 || convErr != nil || offset >= total {
			return core.ReferenceDocumentVersion{}, false, nil
		}
	}
	return core.ReferenceDocumentVersion{}, false, fmt.Errorf("the history of reference document %s still grows after %d requests", documentID, planCorpusRequestLimit)
}
