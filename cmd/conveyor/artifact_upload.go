package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

// artifactListPageSize is the page the list command asks for, the largest
// page the server serves.
const artifactListPageSize = 200

// planningExtensionTypes maps a file extension to the media type the upload
// declares when --content-type is absent. The server still checks the bytes,
// so the extension only fills in the declaration.
var planningExtensionTypes = map[string]string{
	".json":     "application/json",
	".html":     "text/html",
	".htm":      "text/html",
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".txt":      "text/plain",
	".png":      "image/png",
	".jpg":      "image/jpeg",
	".jpeg":     "image/jpeg",
	".webp":     "image/webp",
}

// planningUpload is one planning file upload as the command sends it.
type planningUpload struct {
	TaskID      string
	CrateID     string
	Name        string
	ContentType string
	Content     []byte
}

// planningContentType returns the declared type, or the type the file name's
// extension names.
func planningContentType(declared, filename string) (string, error) {
	if declared = strings.TrimSpace(declared); declared != "" {
		return declared, nil
	}
	if media, ok := planningExtensionTypes[strings.ToLower(filepath.Ext(filename))]; ok {
		return media, nil
	}
	return "", fmt.Errorf("cannot tell the type of %s from its extension; pass --content-type with one of %s", filename, strings.Join(core.PlanningArtifactMediaTypes(), ", "))
}

// multipart builds the upload form. The sha256 field lets the server refuse
// bytes that changed on the way.
func (u planningUpload) multipart() (string, []byte, error) {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	sum := sha256.Sum256(u.Content)
	fields := [][2]string{{"role", string(core.ArtifactRolePlanningContext)}, {"name", u.Name}, {"sha256", hex.EncodeToString(sum[:])}}
	if u.TaskID != "" {
		fields = append(fields, [2]string{"task_id", u.TaskID})
	}
	if u.CrateID != "" {
		fields = append(fields, [2]string{"crate_id", u.CrateID})
	}
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return "", nil, err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipartFileDisposition(u.Name))
	header.Set("Content-Type", u.ContentType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return "", nil, err
	}
	if _, err = part.Write(u.Content); err != nil {
		return "", nil, err
	}
	if err = writer.Close(); err != nil {
		return "", nil, err
	}
	return writer.FormDataContentType(), buffer.Bytes(), nil
}

// uploadPlanningArtifact posts one planning file and returns the stored
// artifact.
func (c *client) uploadPlanningArtifact(upload planningUpload) (core.Artifact, error) {
	contentType, body, err := upload.multipart()
	if err != nil {
		return core.Artifact{}, err
	}
	var artifact core.Artifact
	err = c.doHeaders(http.MethodPost, "/v1/artifacts", body, &artifact, map[string]string{"Content-Type": contentType})
	return artifact, err
}

// listArtifacts reads every page of the artifact list, filtered by task and
// crate when either is set.
func (c *client) listArtifacts(taskID, crateID string) ([]core.Artifact, error) {
	var all []core.Artifact
	for offset := 0; ; {
		query := url.Values{"limit": {strconv.Itoa(artifactListPageSize)}, "offset": {strconv.Itoa(offset)}}
		if taskID != "" {
			query.Set("task_id", taskID)
		}
		if crateID != "" {
			query.Set("crate_id", crateID)
		}
		body, header, err := c.getRawWithHeader("/v1/artifacts?" + query.Encode())
		if err != nil {
			return nil, err
		}
		var page []core.Artifact
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("read artifact list: %w", err)
		}
		all = append(all, page...)
		offset += len(page)
		total, err := strconv.Atoi(header.Get("X-Conveyor-Total"))
		if err != nil {
			return nil, fmt.Errorf("invalid X-Conveyor-Total %q", header.Get("X-Conveyor-Total"))
		}
		if len(page) == 0 || offset >= total {
			return all, nil
		}
	}
}

func artifactUploadCmd() *cobra.Command {
	var file, taskID, crateID, name, contentType string
	var asJSON bool
	command := &cobra.Command{
		Use:   "upload --file <path> (--task <task-id> | --crate <crate-id>)",
		Short: "Attach a planning file to an open task or crate before work starts",
		Long: "Attach a planning file to an open task, or to an open crate, before any implement, verify, or review work order of the task is claimed. " +
			"Accepted types are " + strings.Join(core.PlanningArtifactMediaTypes(), ", ") + ". " +
			"Every plan, implement, verify, and review work order of the task, or of each member task of the crate, lists the file for workers to read.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (taskID == "") == (crateID == "") {
				return fmt.Errorf("name exactly one of --task or --crate")
			}
			if strings.TrimSpace(file) == "" {
				return fmt.Errorf("--file is required")
			}
			content, err := readPlanningFile(file)
			if err != nil {
				return err
			}
			if name == "" {
				name = filepath.Base(file)
			}
			media, err := planningContentType(contentType, name)
			if err != nil {
				return err
			}
			c := newClient()
			artifact, err := c.uploadPlanningArtifact(planningUpload{TaskID: taskID, CrateID: crateID, Name: name, ContentType: media, Content: content})
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(artifact)
			}
			owner := "task " + artifact.TaskID
			if artifact.CrateID != "" {
				owner = "crate " + artifact.CrateID
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Attached %s to %s as artifact %s (%s, %d bytes).\n", artifact.Name, owner, artifact.ID, artifact.ContentType, artifact.SizeBytes)
			return err
		},
	}
	command.Flags().StringVar(&file, "file", "", "path of the file to attach")
	command.Flags().StringVar(&taskID, "task", "", "open task that takes the file")
	command.Flags().StringVar(&crateID, "crate", "", "open crate that takes the file")
	command.Flags().StringVar(&name, "name", "", "file name to store (default: the file's base name)")
	command.Flags().StringVar(&contentType, "content-type", "", "media type (default: from the file extension)")
	command.Flags().BoolVar(&asJSON, "json", false, "print the stored artifact as JSON")
	return command
}

// readPlanningFile reads at most one byte more than the largest artifact, so
// an oversized file fails here without reading it whole.
func readPlanningFile(path string) ([]byte, error) {
	handle, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	content, err := io.ReadAll(io.LimitReader(handle, core.MaxArtifactBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > core.MaxArtifactBytes {
		return nil, fmt.Errorf("%s exceeds the 25 MiB artifact limit", path)
	}
	return content, nil
}

func artifactListCmd() *cobra.Command {
	var taskID, crateID string
	var asJSON bool
	command := &cobra.Command{
		Use:   "list [--task <task-id>] [--crate <crate-id>]",
		Short: "List artifacts, or the artifacts of one task or crate",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			artifacts, err := newClient().listArtifacts(taskID, crateID)
			if err != nil {
				return err
			}
			if asJSON {
				if artifacts == nil {
					artifacts = []core.Artifact{}
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(artifacts)
			}
			out := cmd.OutOrStdout()
			if len(artifacts) == 0 {
				_, err := fmt.Fprintln(out, "No artifacts.")
				return err
			}
			for _, artifact := range artifacts {
				owner := "-"
				switch {
				case artifact.TaskID != "":
					owner = "task " + artifact.TaskID
				case artifact.CrateID != "":
					owner = "crate " + artifact.CrateID
				case artifact.RequirementID != "":
					owner = "requirement " + artifact.RequirementID
				case artifact.PlanningSessionID != "":
					owner = "planning session " + artifact.PlanningSessionID
				}
				if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%d\t%s\t%s\n", artifact.ID, artifact.Name, artifact.ContentType, artifact.SizeBytes, artifact.Role, owner); err != nil {
					return err
				}
			}
			return nil
		},
	}
	command.Flags().StringVar(&taskID, "task", "", "list only the artifacts of this task")
	command.Flags().StringVar(&crateID, "crate", "", "list only the artifacts of this crate")
	command.Flags().BoolVar(&asJSON, "json", false, "print the artifacts as JSON")
	return command
}
