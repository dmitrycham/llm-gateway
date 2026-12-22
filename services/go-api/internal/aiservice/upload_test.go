package aiservice_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
)

func upload(t *testing.T, c *aiservice.Client, u aiservice.UploadRequest) (aiservice.Uploaded, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return c.Upload(ctx, u)
}

func uploadRequest(content string) aiservice.UploadRequest {
	return aiservice.UploadRequest{
		RequestID: uuid.NewString(), WorkspaceID: uuid.New(), Title: "t",
		File: strings.NewReader(content), Size: int64(len(content)),
	}
}

func acceptedJSON(document, version, job uuid.UUID, deduplicated bool) string {
	return `{"document_id":"` + document.String() + `","version_id":"` + version.String() +
		`","job_id":"` + job.String() + `","deduplicated":` + strconv.FormatBool(deduplicated) + `}`
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err //nolint:wrapcheck // passes io.EOF on
}

func TestUploadRequest(t *testing.T) {
	documentID := uuid.New()
	for name, given := range map[string]uuid.NullUUID{
		"new document": {}, "new version": {UUID: documentID, Valid: true},
	} {
		t.Run(name, func(t *testing.T) {
			type seen struct {
				method, path   string
				header         http.Header
				length, read   int64
				chunked        bool
				values         map[string][]string
				filename, file string
			}
			got := make(chan seen, 1)
			c := newClient(t, 4*time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
				s := seen{
					method: r.Method, path: r.URL.Path, header: r.Header.Clone(), length: r.ContentLength,
					chunked: len(r.TransferEncoding) > 0,
				}
				counted := &countingReader{r: r.Body}
				r.Body = io.NopCloser(counted)
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("parse: %v", err)
				} else {
					s.values = r.MultipartForm.Value
					if files := r.MultipartForm.File["file"]; len(files) == 1 {
						s.filename = files[0].Filename
						if f, err := files[0].Open(); err == nil {
							b, _ := io.ReadAll(f)
							s.file = string(b)
						}
					}
				}
				_, _ = io.Copy(io.Discard, r.Body)
				s.read = counted.n
				got <- s
				respond(w, http.StatusAccepted, acceptedJSON(uuid.New(), uuid.New(), uuid.New(), false))
			}))
			content := "line one\r\n--boundary\x00\xff"
			u := uploadRequest(content)
			u.Title, u.DocumentID = `A title "quoted"`, given
			if _, err := upload(t, c, u); err != nil {
				t.Fatal(err)
			}
			s := <-got
			if s.method != http.MethodPost || s.path != "/internal/v1/workspaces/"+u.WorkspaceID.String()+"/documents" {
				t.Errorf("%s %s", s.method, s.path)
			}
			if s.header.Get("Authorization") != "Bearer tok" || s.header.Get("X-Request-ID") != u.RequestID {
				t.Errorf("headers = %v", s.header)
			}
			ms, err := strconv.Atoi(s.header.Get("X-Request-Deadline-Ms"))
			if err != nil || ms < 3000 || ms > 6000 {
				t.Errorf("X-Request-Deadline-Ms = %q", s.header.Get("X-Request-Deadline-Ms"))
			}
			if s.chunked || s.length <= int64(len(content)) || s.length != s.read {
				t.Errorf("Content-Length = %d, body of %d bytes, chunked %v", s.length, s.read, s.chunked)
			}
			if s.file != content || s.filename != "document" {
				t.Errorf("file = %q named %q", s.file, s.filename)
			}
			wantFields := 1
			if given.Valid {
				wantFields = 2
				if v := s.values["document_id"]; len(v) != 1 || v[0] != documentID.String() {
					t.Errorf("document_id = %v", v)
				}
			}
			if v := s.values["title"]; len(v) != 1 || v[0] != u.Title || len(s.values) != wantFields {
				t.Errorf("values = %v", s.values)
			}
		})
	}
}

func TestUploadAnswer(t *testing.T) {
	want := aiservice.Uploaded{DocumentID: uuid.New(), VersionID: uuid.New(), JobID: uuid.New(), Deduplicated: true}
	c := newClient(t, 0, serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		respond(w, http.StatusAccepted, acceptedJSON(want.DocumentID, want.VersionID, want.JobID, true))
	}))
	got, err := upload(t, c, uploadRequest("x"))
	if err != nil || got != want {
		t.Errorf("Upload() = %+v, %v; want %+v", got, err, want)
	}
}

func TestUploadErrors(t *testing.T) {
	id := uuid.New()
	errBody := func(code string) string {
		return `{"error":{"code":"` + code + `","message":"TEXT-OF-AI","retryable":true},"request_id":"r"}`
	}
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		wantStatus int // 0: ErrUnavailable
		wantCode   string
	}{
		{"jobs", 429, errBody("too_many_jobs"), "7", 429, "too_many_jobs"},
		{"file type", 422, errBody("unsupported_file_type"), "", 422, "unsupported_file_type"},
		{"401 without the format", 401, `{}`, "", 401, ""},
		{"503 without the format", 503, `{}`, "", 0, ""},
		{"202 broken", 202, `{"document_id":"SECRET`, "", 0, ""},
		{"202 text", 202, `ok`, "", 0, ""},
		{"202 empty", 202, `{}`, "", 0, ""},
		{"202 without job", 202, acceptedJSON(id, id, uuid.Nil, false), "", 0, ""},
		{"202 without version", 202, acceptedJSON(id, uuid.Nil, id, false), "", 0, ""},
		{"202 without document", 202, acceptedJSON(uuid.Nil, id, id, false), "", 0, ""},
		{"200 is not accepted", 200, acceptedJSON(id, id, id, false), "", 200, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := newClient(t, 0, serve(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				respond(w, tc.status, tc.body)
			}))
			got, err := upload(t, c, uploadRequest("x"))
			if err == nil || got != (aiservice.Uploaded{}) {
				t.Fatalf("Upload() = %+v, %v; want an error", got, err)
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want 1", calls.Load())
			}
			if strings.Contains(err.Error(), "TEXT-OF-AI") || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error quotes the answer: %v", err)
			}
			if tc.wantStatus == 0 {
				if !errors.Is(err, aiservice.ErrUnavailable) {
					t.Errorf("error = %v, want ErrUnavailable", err)
				}
				return
			}
			var aiErr *aiservice.Error
			if !errors.As(err, &aiErr) || aiErr.Status != tc.wantStatus || aiErr.Code != tc.wantCode {
				t.Fatalf("error = %v, want status %d code %q", err, tc.wantStatus, tc.wantCode)
			}
			if tc.retryAfter != "" && (aiErr.RetryAfter == nil || *aiErr.RetryAfter != 7) {
				t.Errorf("RetryAfter = %v", aiErr.RetryAfter)
			}
		})
	}
}

func TestUploadNeedsTimeLeft(t *testing.T) {
	var calls atomic.Int32
	c := newClient(t, time.Minute, serve(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	if _, err := upload(t, c, uploadRequest("x")); !errors.Is(err, aiservice.ErrDeadline) {
		t.Errorf("error = %v, want ErrDeadline", err)
	}
	if _, err := c.Upload(context.Background(), uploadRequest("x")); err == nil {
		t.Error("a context without a deadline was accepted")
	}
	if calls.Load() != 0 {
		t.Errorf("calls = %d, want 0", calls.Load())
	}
}

func TestUploadDeadline(t *testing.T) {
	c := newClient(t, 0, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Upload(ctx, uploadRequest("x")); !errors.Is(err, aiservice.ErrDeadline) {
		t.Errorf("error = %v, want ErrDeadline", err)
	}
}
