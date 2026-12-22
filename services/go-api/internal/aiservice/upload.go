package aiservice

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiclient"
)

// uploadFileName is sent for every file: ai-service ignores the name.
const uploadFileName = "document"

// UploadRequest is one file. WorkspaceID comes from the verified session, never from the client.
type UploadRequest struct {
	RequestID   string
	WorkspaceID uuid.UUID
	// DocumentID is the document that gets a new version; not valid for a new document.
	DocumentID uuid.NullUUID
	Title      string
	File       io.Reader
	// Size is the exact number of bytes in File.
	Size int64
}

// Uploaded is an accepted upload; its indexing runs later.
type Uploaded struct {
	DocumentID uuid.UUID
	VersionID  uuid.UUID
	JobID      uuid.UUID
	// Deduplicated means that the workspace already had the content.
	Deduplicated bool
}

// Upload sends a file, once. ctx must have a deadline. A failure is an *Error, ErrDeadline,
// ErrCanceled or ErrUnavailable, possibly wrapped.
func (c *Client) Upload(ctx context.Context, u UploadRequest) (Uploaded, error) {
	budget, err := c.budget(ctx)
	if err != nil {
		return Uploaded{}, err
	}
	head, tail, contentType, err := uploadForm(u)
	if err != nil {
		return Uploaded{}, fmt.Errorf("aiservice: write form: %w", err)
	}
	// The size is known, so the body does not have to be chunked.
	setLength := func(_ context.Context, req *http.Request) error {
		req.ContentLength = int64(len(head)) + u.Size + int64(len(tail))
		return nil
	}
	// No traceparent parameter: the transport injects the header.
	resp, err := c.api.UploadDocumentWithBodyWithResponse(ctx, u.WorkspaceID,
		&aiclient.UploadDocumentParams{XRequestID: u.RequestID, XRequestDeadlineMs: budget},
		contentType, io.MultiReader(bytes.NewReader(head), u.File, bytes.NewReader(tail)), setLength)
	if err != nil {
		return Uploaded{}, callError(ctx, err)
	}
	if resp.StatusCode() != http.StatusAccepted {
		return Uploaded{}, answerError(resp.StatusCode(), resp.Body, resp.HTTPResponse.Header)
	}
	accepted := resp.JSON202
	if accepted == nil || accepted.DocumentId == uuid.Nil || accepted.VersionId == uuid.Nil ||
		accepted.JobId == uuid.Nil {
		return Uploaded{}, fmt.Errorf("%w: unreadable answer", ErrUnavailable)
	}
	return Uploaded{
		DocumentID:   accepted.DocumentId,
		VersionID:    accepted.VersionId,
		JobID:        accepted.JobId,
		Deduplicated: accepted.Deduplicated,
	}, nil
}

// uploadForm returns the multipart text before and after the bytes of the file, so the file itself
// is not copied.
func uploadForm(u UploadRequest) (head, tail []byte, contentType string, err error) {
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	if err := w.WriteField("title", u.Title); err != nil {
		return nil, nil, "", err //nolint:wrapcheck // the caller wraps it
	}
	if u.DocumentID.Valid {
		if err := w.WriteField("document_id", u.DocumentID.UUID.String()); err != nil {
			return nil, nil, "", err //nolint:wrapcheck // the caller wraps it
		}
	}
	if _, err := w.CreateFormFile("file", uploadFileName); err != nil {
		return nil, nil, "", err //nolint:wrapcheck // the caller wraps it
	}
	fileStart := form.Len()
	if err := w.Close(); err != nil {
		return nil, nil, "", err //nolint:wrapcheck // the caller wraps it
	}
	return form.Bytes()[:fileStart], form.Bytes()[fileStart:], w.FormDataContentType(), nil
}
