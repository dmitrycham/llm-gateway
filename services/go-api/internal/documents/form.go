package documents

import (
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
)

// The fields of UploadDocumentRequest.
const (
	fileField       = "file"
	titleField      = "title"
	documentIDField = "document_id"
)

const (
	// maxExtraBytes is what a body may have on top of the file: the other fields and the
	// multipart text.
	maxExtraBytes = 128 << 10
	// maxFormMemory is the part of a file that stays in memory. The rest of a larger one goes to a
	// temporary file.
	maxFormMemory = 1 << 20
	// maxTitleLength is in Unicode code points.
	maxTitleLength = 200
	// uuidLength is the length of the UUID form of public.yaml. The other forms that uuid.Parse
	// accepts all have another length.
	uuidLength = 36
	// limitFile is the value of details.limit.
	limitFile = "file"
)

// readForm reads the whole body. The caller has to remove the temporary files of the form. cause
// is only for the log, and nil for an error of the client: the errors of the parser may quote the
// body.
func readForm(w http.ResponseWriter, r *http.Request, maxBytes int64) (form *multipart.Form, apiErr *apierror.Error, cause error) {
	// MultipartReader also accepts multipart/mixed.
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		return nil, jsonbody.Invalid(), nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+maxExtraBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, jsonbody.Invalid(), nil
	}
	form, err = reader.ReadForm(maxFormMemory)
	var (
		bodyErr *http.MaxBytesError
		pathErr *fs.PathError
	)
	switch {
	case err == nil:
		return form, nil, nil
	case errors.As(err, &bodyErr), errors.Is(err, multipart.ErrMessageTooLarge):
		return nil, fileTooLarge(maxBytes), nil
	case errors.As(err, &pathErr):
		e := internalError()
		return nil, &e, withoutPath(err)
	}
	// Incomplete or malformed, or the client stalled or left.
	return nil, jsonbody.Invalid(), nil
}

// formFields is a checked UploadDocumentRequest.
type formFields struct {
	file *multipart.FileHeader
	// title is never empty: without the field it is the name of the file.
	title      string
	documentID uuid.NullUUID
}

// checkForm checks every field and reports all broken ones together, without their values.
func checkForm(form *multipart.Form, maxBytes int64) (formFields, *apierror.Error) {
	var (
		fields   formFields
		problems []jsonbody.FieldError
	)
	report := func(path, reason string) {
		problems = append(problems, jsonbody.FieldError{Path: path, Reason: reason})
	}

	// A part without a file name is a value.
	files := form.File[fileField]
	for _, file := range files {
		if file.Size > maxBytes {
			return formFields{}, fileTooLarge(maxBytes)
		}
	}
	if len(files) == 1 && len(form.Value[fileField]) == 0 {
		fields.file = files[0]
	} else {
		report(fileField, "must be exactly one file")
	}

	titles := form.Value[titleField]
	switch {
	case len(titles) > 1 || len(form.File[titleField]) > 0:
		report(titleField, "must be one text field")
	case len(titles) == 1:
		fields.title = titles[0]
		if reason := titleProblem(fields.title); reason != "" {
			report(titleField, reason)
		}
	case fields.file != nil:
		fields.title = titleOfFile(fields.file.Filename)
		if reason := titleProblem(fields.title); reason != "" {
			report(titleField, reason)
		}
	}

	ids := form.Value[documentIDField]
	if len(ids) > 0 || len(form.File[documentIDField]) > 0 {
		var ok bool
		if fields.documentID, ok = parseUUID(ids); !ok || len(form.File[documentIDField]) > 0 {
			report(documentIDField, "must be one UUID")
		}
	}

	if hasUnknown(form.Value) || hasUnknown(form.File) {
		report(jsonbody.RootPath, "has an unknown field")
	}
	if len(problems) > 0 {
		e := apierror.New(http.StatusUnprocessableEntity, apierror.CodeValidationFailed, false).
			With("fields", problems)
		return formFields{}, &e
	}
	return fields, nil
}

func hasUnknown[V any](fields map[string]V) bool {
	for name := range fields {
		if !slices.Contains([]string{fileField, titleField, documentIDField}, name) {
			return true
		}
	}
	return false
}

// parseUUID accepts exactly one value, in the UUID form of public.yaml.
func parseUUID(values []string) (uuid.NullUUID, bool) {
	if len(values) != 1 || len(values[0]) != uuidLength {
		return uuid.NullUUID{}, false
	}
	id, err := uuid.Parse(values[0])
	return uuid.NullUUID{UUID: id, Valid: err == nil}, err == nil
}

// titleProblem returns why ai-service or public.yaml would refuse the title, or "".
func titleProblem(title string) string {
	switch {
	case !utf8.ValidString(title):
		return "must be valid UTF-8"
	case strings.ContainsRune(title, 0):
		// PostgreSQL text cannot hold it.
		return "must not contain a NUL character"
	case jsonbody.IsBlank(title):
		return "must not be blank"
	case utf8.RuneCountInString(title) > maxTitleLength:
		return "must have at most 200 characters"
	}
	return ""
}

// titleOfFile is the title of an upload without one: the file name without its directories, cut to
// the maximum length. Some clients send a whole path, and one of Windows has backslashes.
func titleOfFile(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	length := 0
	for i := range name {
		if length == maxTitleLength {
			return name[:i]
		}
		length++
	}
	return name
}

func fileTooLarge(maxBytes int64) *apierror.Error {
	e := apierror.New(http.StatusRequestEntityTooLarge, apierror.CodeFileTooLarge, false).
		With("limit", limitFile).With("max_bytes", maxBytes)
	return &e
}

// withoutPath leaves the path of a temporary file out of its error.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return fmt.Errorf("temporary file: %s: %w", pathErr.Op, pathErr.Err)
	}
	return errors.New("temporary file: unknown error")
}
