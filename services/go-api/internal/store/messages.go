package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Roles and statuses of app.chat_messages.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"

	StatusAccepted  = "accepted"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
)

// uniqueViolation is the SQLSTATE of a duplicate key.
const uniqueViolation = "23505"

// ErrMessageNotFound means that the session has no question with the ID.
var ErrMessageNotFound = errors.New("store: message not found")

// Source is one cited source as it was when the answer was generated (FR-04), and the JSON
// form of an element of app.chat_messages.sources.
type Source struct {
	Label      string    `json:"label"`
	DocumentID uuid.UUID `json:"document_id"`
	VersionID  uuid.UUID `json:"version_id"`
	ChunkID    uuid.UUID `json:"chunk_id"`
	Title      string    `json:"title"`
	Section    *string   `json:"section"`
	URL        *string   `json:"url"`
	Available  bool      `json:"available"`
}

// Failure is why a question has no answer: the code and the HTTP status of the error answer.
type Failure struct {
	Code string
	// Retryable means that a retry with the same idempotency key runs the question again.
	Retryable bool
	Status    int
}

// Answer is the stored answer of a question (an assistant row).
type Answer struct {
	Content       string
	Grounding     string
	Sources       []Source
	ModelProvider string
	ModelName     string
	// RequestID is the request that produced the answer.
	RequestID uuid.UUID
}

// Question is a user message with its outcome.
type Question struct {
	ID     uuid.UUID
	Status string
	// RequestID is the request that asked the question first.
	RequestID uuid.UUID
	CreatedAt time.Time
	// Answer is set exactly when Status is completed, Failure when it is failed.
	Answer  *Answer
	Failure *Failure
}

// Message is one row of the session history.
type Message struct {
	ID        uuid.UUID
	Role      string
	Content   string
	Status    string
	RequestID uuid.UUID
	CreatedAt time.Time
	// Grounding and Sources are set for an assistant message, Failure for a failed question.
	Grounding string
	Sources   []Source
	Failure   *Failure
}

// Turn is one message of the history that ai-service gets.
type Turn struct {
	Role    string
	Content string
}

// NewQuestion is what StartQuestion stores.
type NewQuestion struct {
	SessionID uuid.UUID
	// KeyHash and RequestHash are the idempotency hashes, 32 bytes each.
	KeyHash     []byte
	RequestHash []byte
	Content     string
	RequestID   uuid.UUID
	// LockFor is how long the run holds the question.
	LockFor time.Duration
}

// StartState is what StartQuestion decided.
type StartState int

const (
	// StartRun: the caller holds the question until the lock ends, and has to finish it with
	// CompleteQuestion or FailQuestion.
	StartRun StartState = iota + 1
	// StartCompleted: the question has an answer (Question.Answer).
	StartCompleted
	// StartFailed: the question failed for good (Question.Failure).
	StartFailed
	// StartInProgress: another run holds the question for LockLeft.
	StartInProgress
	// StartKeyReused: the key belongs to another request body.
	StartKeyReused
	// StartLimitReached: the session has no question left.
	StartLimitReached
	// StartSessionExpired: the session has expired.
	StartSessionExpired
)

// Start is the result of StartQuestion.
type Start struct {
	State StartState
	// Question is set for StartRun, StartCompleted, StartFailed and StartInProgress. After a
	// lost race for the key, its ID is unknown (uuid.Nil).
	Question Question
	// LockLeft is set for StartInProgress.
	LockLeft time.Duration
}

// NewAnswer is the outcome of a completed run.
type NewAnswer struct {
	SessionID   uuid.UUID
	WorkspaceID uuid.UUID
	QuestionID  uuid.UUID
	Answer      Answer
}

// StartQuestion finds or creates the question of the idempotency key, in one transaction
// that holds the lock of the session row, so the questions of a session start one by one.
//
// A new question counts toward the limit of the session. An unfinished one whose lock has
// ended, or that failed with a retryable error, is taken over without counting again.
func (s *Store) StartQuestion(ctx context.Context, q NewQuestion) (Start, error) {
	var start Start
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		start, err = startQuestion(ctx, tx, q)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		// A parallel request with the same key won.
		return Start{State: StartInProgress, LockLeft: time.Second}, nil
	}
	if errors.Is(err, ErrSessionNotFound) {
		return Start{}, ErrSessionNotFound
	}
	if err != nil {
		return Start{}, fmt.Errorf("store: start question: %w", err)
	}
	return start, nil
}

func startQuestion(ctx context.Context, tx pgx.Tx, q NewQuestion) (Start, error) {
	var (
		workspaceID uuid.UUID
		count       int64
		limits      []byte
		expired     bool
	)
	err := tx.QueryRow(ctx, `
		SELECT v.workspace_id, v.message_count, s.session_limits, v.expires_at <= clock_timestamp()
		FROM app.visitor_sessions v
		JOIN app.sites s ON s.id = v.site_id
		WHERE v.id = $1
		FOR UPDATE OF v`,
		q.SessionID,
	).Scan(&workspaceID, &count, &limits, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return Start{}, ErrSessionNotFound
	}
	if err != nil {
		return Start{}, fmt.Errorf("lock session: %w", err)
	}
	if expired {
		return Start{State: StartSessionExpired}, nil
	}

	var (
		found       Question
		sameRequest bool
		lockLeft    float64
	)
	// A second statement, so it sees the rows of the transaction that held the lock before.
	err = tx.QueryRow(ctx, `
		SELECT id, status, request_id, created_at, request_hash = $3,
			GREATEST(COALESCE(extract(epoch FROM locked_until - clock_timestamp()), 0), 0)::double precision
		FROM app.chat_messages
		WHERE session_id = $1 AND idem_key_hash = $2`,
		q.SessionID, q.KeyHash, q.RequestHash,
	).Scan(&found.ID, &found.Status, &found.RequestID, &found.CreatedAt, &sameRequest, &lockLeft)
	if errors.Is(err, pgx.ErrNoRows) {
		return insertQuestion(ctx, tx, q, workspaceID, count, maxMessages(limits))
	}
	if err != nil {
		return Start{}, fmt.Errorf("find question: %w", err)
	}
	if !sameRequest {
		return Start{State: StartKeyReused}, nil
	}

	switch {
	case found.Status == StatusAccepted && lockLeft > 0:
		return Start{
			State:    StartInProgress,
			Question: found,
			LockLeft: time.Duration(lockLeft * float64(time.Second)),
		}, nil
	case found.Status == StatusAccepted:
		return takeOver(ctx, tx, q, found)
	}
	found, err = readQuestion(ctx, tx, q.SessionID, found.ID)
	if err != nil {
		return Start{}, err
	}
	switch {
	case found.Status == StatusCompleted:
		return Start{State: StartCompleted, Question: found}, nil
	case found.Failure != nil && !found.Failure.Retryable:
		return Start{State: StartFailed, Question: found}, nil
	}
	return takeOver(ctx, tx, q, found)
}

// insertQuestion stores a new question and counts it, unless the session is at its limit.
func insertQuestion(ctx context.Context, tx pgx.Tx, q NewQuestion, workspaceID uuid.UUID, count, limit int64,
) (Start, error) {
	if count >= limit {
		return Start{State: StartLimitReached}, nil
	}
	created := Question{ID: newID(), Status: StatusAccepted, RequestID: q.RequestID}
	// created_at is the clock after the wait for the session lock, so it follows the order in
	// which the questions of a session started.
	if err := tx.QueryRow(ctx, `
		INSERT INTO app.chat_messages
			(id, session_id, workspace_id, role, content, status, idem_key_hash, request_hash,
			 locked_until, request_id, created_at)
		VALUES ($1, $2, $3, 'user', $4, 'accepted', $5, $6,
			clock_timestamp() + make_interval(secs => $7::double precision), $8, clock_timestamp())
		RETURNING created_at`,
		created.ID, q.SessionID, workspaceID, q.Content, q.KeyHash, q.RequestHash, seconds(q.LockFor), q.RequestID,
	).Scan(&created.CreatedAt); err != nil {
		return Start{}, fmt.Errorf("insert question: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE app.visitor_sessions SET message_count = message_count + 1 WHERE id = $1`, q.SessionID,
	); err != nil {
		return Start{}, fmt.Errorf("count question: %w", err)
	}
	return Start{State: StartRun, Question: created}, nil
}

// takeOver gives an unfinished question to a new run.
func takeOver(ctx context.Context, tx pgx.Tx, q NewQuestion, found Question) (Start, error) {
	if _, err := tx.Exec(ctx, `
		UPDATE app.chat_messages
		SET status = 'accepted', error_code = NULL, error_retryable = NULL, error_status = NULL,
			locked_until = clock_timestamp() + make_interval(secs => $2::double precision), updated_at = now()
		WHERE id = $1`,
		found.ID, seconds(q.LockFor),
	); err != nil {
		return Start{}, fmt.Errorf("take over question: %w", err)
	}
	found.Status, found.Failure = StatusAccepted, nil
	return Start{State: StartRun, Question: found}, nil
}

// HistoryBefore returns the last limit completed messages of the session before the question,
// oldest first. An empty answer is left out: ai-service refuses an empty message.
func (s *Store) HistoryBefore(ctx context.Context, sessionID, questionID uuid.UUID, limit int) ([]Turn, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT role, content FROM (
			SELECT m.role, m.content, m.created_at, m.id
			FROM app.chat_messages m
			JOIN app.chat_messages q ON q.id = $2 AND q.session_id = m.session_id
			WHERE m.session_id = $1 AND m.status = 'completed' AND m.content <> ''
				AND (m.created_at, m.id) < (q.created_at, q.id)
			ORDER BY m.created_at DESC, m.id DESC
			LIMIT $3
		) last
		ORDER BY created_at, id`,
		sessionID, questionID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: history: %w", err)
	}
	turns, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Turn])
	if err != nil {
		return nil, fmt.Errorf("store: history: %w", err)
	}
	return turns, nil
}

// CompleteQuestion stores the answer and completes the question, in one transaction. When a
// parallel run has already stored an answer, that one stays. It returns the stored question.
func (s *Store) CompleteQuestion(ctx context.Context, a NewAnswer) (Question, error) {
	sources := a.Answer.Sources
	if sources == nil {
		sources = []Source{} // [], not null
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return Question{}, fmt.Errorf("store: complete question: encode sources: %w", err)
	}
	var completed Question
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The conflict waits for the other transaction to end, so the statements below see its row.
		if _, err := tx.Exec(ctx, `
			INSERT INTO app.chat_messages
				(id, session_id, workspace_id, role, content, status, reply_to, grounding, sources,
				 model_provider, model_name, request_id)
			VALUES ($1, $2, $3, 'assistant', $4, 'completed', $5, $6, $7::text::jsonb, $8, $9, $10)
			ON CONFLICT (reply_to) DO NOTHING`,
			newID(), a.SessionID, a.WorkspaceID, a.Answer.Content, a.QuestionID, a.Answer.Grounding,
			string(encoded), a.Answer.ModelProvider, a.Answer.ModelName, a.Answer.RequestID,
		); err != nil {
			return fmt.Errorf("insert answer: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE app.chat_messages
			SET status = 'completed', error_code = NULL, error_retryable = NULL, error_status = NULL,
				locked_until = NULL, updated_at = now()
			WHERE id = $1 AND session_id = $2`,
			a.QuestionID, a.SessionID,
		); err != nil {
			return fmt.Errorf("update question: %w", err)
		}
		var err error
		completed, err = readQuestion(ctx, tx, a.SessionID, a.QuestionID)
		return err
	})
	if err != nil {
		return Question{}, fmt.Errorf("store: complete question: %w", err)
	}
	return completed, nil
}

// FailQuestion stores why the question has no answer. A question that is no longer accepted
// stays as it is: a parallel run has finished it.
func (s *Store) FailQuestion(ctx context.Context, questionID uuid.UUID, f Failure) error {
	if _, err := s.pool.Exec(ctx, `
		UPDATE app.chat_messages
		SET status = 'failed', error_code = $2, error_retryable = $3, error_status = $4,
			locked_until = NULL, updated_at = now()
		WHERE id = $1 AND role = 'user' AND status = 'accepted'`,
		questionID, f.Code, f.Retryable, f.Status,
	); err != nil {
		return fmt.Errorf("store: fail question: %w", err)
	}
	return nil
}

// Question returns a question of the session with its outcome.
func (s *Store) Question(ctx context.Context, sessionID, questionID uuid.UUID) (Question, error) {
	question, err := readQuestion(ctx, s.pool, sessionID, questionID)
	if errors.Is(err, ErrMessageNotFound) {
		return Question{}, ErrMessageNotFound
	}
	if err != nil {
		return Question{}, fmt.Errorf("store: question: %w", err)
	}
	return question, nil
}

// rowQuerier reads one row: the pool, or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readQuestion reads a question and its answer in one statement, so both are of one moment.
func readQuestion(ctx context.Context, db rowQuerier, sessionID, questionID uuid.UUID) (Question, error) {
	var (
		q                                   Question
		failure                             failureColumns
		content, grounding, provider, model *string
		sources                             []byte
		requestID                           uuid.NullUUID
	)
	err := db.QueryRow(ctx, `
		SELECT q.id, q.status, q.request_id, q.created_at, q.error_code, q.error_retryable, q.error_status,
			a.content, a.grounding, a.sources, a.model_provider, a.model_name, a.request_id
		FROM app.chat_messages q
		LEFT JOIN app.chat_messages a ON a.reply_to = q.id
		WHERE q.id = $2 AND q.session_id = $1 AND q.role = 'user'`,
		sessionID, questionID,
	).Scan(&q.ID, &q.Status, &q.RequestID, &q.CreatedAt, &failure.code, &failure.retryable, &failure.status,
		&content, &grounding, &sources, &provider, &model, &requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Question{}, ErrMessageNotFound
	}
	if err != nil {
		return Question{}, fmt.Errorf("read question: %w", err)
	}
	q.Failure = failure.value()
	if q.Status != StatusCompleted {
		return q, nil
	}
	if !requestID.Valid {
		return Question{}, errors.New("read question: completed without an answer")
	}
	q.Answer = &Answer{
		Content:       deref(content),
		Grounding:     deref(grounding),
		ModelProvider: deref(provider),
		ModelName:     deref(model),
		RequestID:     requestID.UUID,
	}
	q.Answer.Sources, err = decodeSources(sources)
	return q, err
}

// Messages returns every message of the session, oldest first.
func (s *Store) Messages(ctx context.Context, sessionID uuid.UUID) ([]Message, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, role, content, status, request_id, created_at, error_code, error_retryable, error_status,
			grounding, sources
		FROM app.chat_messages
		WHERE session_id = $1
		ORDER BY created_at, id`,
		sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: messages: %w", err)
	}
	messages, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Message, error) {
		var (
			m         Message
			failure   failureColumns
			grounding *string
			sources   []byte
		)
		if err := row.Scan(&m.ID, &m.Role, &m.Content, &m.Status, &m.RequestID, &m.CreatedAt,
			&failure.code, &failure.retryable, &failure.status, &grounding, &sources); err != nil {
			return Message{}, fmt.Errorf("scan: %w", err)
		}
		m.Failure = failure.value()
		m.Grounding = deref(grounding)
		if sources == nil {
			return m, nil
		}
		var err error
		m.Sources, err = decodeSources(sources)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: messages: %w", err)
	}
	return messages, nil
}

// failureColumns are the error columns of a row, all NULL unless the question failed.
type failureColumns struct {
	code      *string
	retryable *bool
	status    *int16
}

func (c failureColumns) value() *Failure {
	if c.code == nil {
		return nil
	}
	return &Failure{Code: *c.code, Retryable: deref(c.retryable), Status: int(deref(c.status))}
}

// decodeSources reads the snapshot of the sources; the result is never nil.
func decodeSources(raw []byte) ([]Source, error) {
	sources := []Source{}
	if err := json.Unmarshal(raw, &sources); err != nil {
		// Not wrapped: the error may quote the snapshot, which holds document titles.
		return nil, errors.New("decode sources: invalid snapshot")
	}
	return sources, nil
}
