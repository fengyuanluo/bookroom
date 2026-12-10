package domain

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalidCheckTaskTransition = errors.New("invalid check task status transition")
	ErrCheckTaskRunning           = errors.New("check task already running")
)

type CheckTaskStatus string

const (
	CheckTaskPending   CheckTaskStatus = "pending"
	CheckTaskRunning   CheckTaskStatus = "running"
	CheckTaskSucceeded CheckTaskStatus = "succeeded"
	CheckTaskFailed    CheckTaskStatus = "failed"
	CheckTaskCancelled CheckTaskStatus = "cancelled"
)

type CheckTaskItemStatus string

const (
	CheckItemPending   CheckTaskItemStatus = "pending"
	CheckItemRunning   CheckTaskItemStatus = "running"
	CheckItemPassed    CheckTaskItemStatus = "passed"
	CheckItemFailed    CheckTaskItemStatus = "failed"
	CheckItemSkipped   CheckTaskItemStatus = "skipped"
	CheckItemCancelled CheckTaskItemStatus = "cancelled"
)

type CheckEventType string

const (
	CheckEventStarted     CheckEventType = "check.started"
	CheckEventItemStarted CheckEventType = "check.item_started"
	CheckEventItemPassed  CheckEventType = "check.item_passed"
	CheckEventItemFailed  CheckEventType = "check.item_failed"
	CheckEventCompleted   CheckEventType = "check.completed"
	CheckEventCancelled   CheckEventType = "check.cancelled"
)

type CheckStageFlow string

const (
	CheckFlowSearch    CheckStageFlow = "search"
	CheckFlowDiscovery CheckStageFlow = "discovery"
)

type CheckStageName string

const (
	CheckStageSearch    CheckStageName = "search"
	CheckStageDiscovery CheckStageName = "discovery"
	CheckStageInfo      CheckStageName = "info"
	CheckStageToc       CheckStageName = "toc"
	CheckStageContent   CheckStageName = "content"
)

type CheckStageResult struct {
	Flow         CheckStageFlow      `json:"flow"`
	Stage        CheckStageName      `json:"stage"`
	Status       CheckTaskItemStatus `json:"status"`
	FailureCode  string              `json:"failureCode,omitempty"`
	FailureClass string              `json:"failureClass,omitempty"`
	Message      string              `json:"message,omitempty"`
	ElapsedMS    int64               `json:"elapsedMs,omitempty"`
}

type CheckTask struct {
	TaskID      string
	Status      CheckTaskStatus
	Total       int
	Finished    int
	PassedCount int
	FailedCount int
	TraceID     string
	CreatedAt   time.Time
	CompletedAt *time.Time
	Items       []*CheckTaskItem
}

type CheckTaskItem struct {
	TaskID         string
	SourceID       string
	BookSourceURL  string
	BookSourceName string
	Status         CheckTaskItemStatus
	FailureCode    string
	FailureClass   string
	Message        string
	RespondTime    int64
	KeywordUsed    string
	TimeoutMS      int64
	Stages         []CheckStageResult
	TraceID        string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type CheckEvent struct {
	EventID   int64
	TaskID    string
	SourceID  string
	Type      CheckEventType
	Message   string
	Item      *CheckTaskItem
	TraceID   string
	CreatedAt time.Time
}

// CheckTaskTerminal reports whether status is terminal.
func CheckTaskTerminal(status CheckTaskStatus) bool {
	return status == CheckTaskSucceeded || status == CheckTaskFailed || status == CheckTaskCancelled
}

// CheckOptions controls which stages and parameters a batch check task executes.
type CheckOptions struct {
	CheckContent   *bool
	CheckDiscovery *bool
	CheckInfo      *bool
	CheckSearch    *bool
	CheckToc       *bool
	Keyword        string
	TimeoutMS      int64
}

// CheckTaskCreateRequest creates a check task for the given source IDs.
type CheckTaskCreateRequest struct {
	Options   *CheckOptions
	SourceIDs []string
}

// CheckTaskItemFilter filters check task items during pagination.
type CheckTaskItemFilter struct {
	Status      *CheckTaskItemStatus
	FailureCode string
	Cursor      string
	Limit       int
}

// CheckRepository persists async check tasks and items.
type CheckRepository interface {
	CreateTask(ctx context.Context, task *CheckTask) error
	FindTask(ctx context.Context, taskID string) (*CheckTask, error)
	UpdateTaskStatus(ctx context.Context, taskID string, status CheckTaskStatus, finished int, completedAt *time.Time) error
	SaveItemWithProgress(ctx context.Context, item *CheckTaskItem, finished int) error
	SaveItems(ctx context.Context, items []*CheckTaskItem) error
	ListItemsPage(ctx context.Context, taskID string, status *CheckTaskItemStatus, failureCode string, cursor string, limit int) ([]*CheckTaskItem, int, string, error)
	HasUnfinishedTasks(ctx context.Context) (bool, error)
	FindMissingSourceIDs(ctx context.Context, sourceIDs []string) ([]string, error)
	FailInterruptedTasks(ctx context.Context, completedAt time.Time) (int64, error)
}

type DebugMode string

const (
	DebugModeKeyword      DebugMode = "keyword"
	DebugModeInfoURL      DebugMode = "info_url"
	DebugModeTocURL       DebugMode = "toc_url"
	DebugModeContentURL   DebugMode = "content_url"
	DebugModeDiscoveryURL DebugMode = "discovery_url"
)

type DebugSessionStatus string

const (
	DebugSessionPending   DebugSessionStatus = "pending"
	DebugSessionRunning   DebugSessionStatus = "running"
	DebugSessionSucceeded DebugSessionStatus = "succeeded"
	DebugSessionFailed    DebugSessionStatus = "failed"
	DebugSessionCancelled DebugSessionStatus = "cancelled"
)

func DebugSessionTerminal(status DebugSessionStatus) bool {
	return status == DebugSessionSucceeded || status == DebugSessionFailed || status == DebugSessionCancelled
}

type DebugEventType string

const (
	DebugEventStarted        DebugEventType = "debug.started"
	DebugEventStageStarted   DebugEventType = "debug.stage_started"
	DebugEventLog            DebugEventType = "debug.log"
	DebugEventStageCompleted DebugEventType = "debug.stage_completed"
	DebugEventStageFailed    DebugEventType = "debug.stage_failed"
	DebugEventCompleted      DebugEventType = "debug.completed"
	DebugEventCancelled      DebugEventType = "debug.cancelled"
)

type DebugEventLevel string

const (
	DebugLevelDebug DebugEventLevel = "debug"
	DebugLevelInfo  DebugEventLevel = "info"
	DebugLevelWarn  DebugEventLevel = "warn"
	DebugLevelError DebugEventLevel = "error"
)

type DebugSession struct {
	SessionID   string
	SourceID    string
	Mode        DebugMode
	Status      DebugSessionStatus
	Keyword     string
	URL         string
	TraceID     string
	CreatedAt   time.Time
	CompletedAt *time.Time
}

type DebugEvent struct {
	EventID   int64
	SessionID string
	SourceID  string
	Type      DebugEventType
	Stage     string
	Level     DebugEventLevel
	Message   string
	ElapsedMS int64
	TraceID   string
	Data      map[string]any
	CreatedAt time.Time
}

type DebugSessionCreateRequest struct {
	Keyword string
	Mode    DebugMode
	URL     string
}

type DebugSessionWithEvents struct {
	Session DebugSession
	Events  []*DebugEvent
}

// DebugRepository persists debug sessions and events.
type DebugRepository interface {
	CreateSession(ctx context.Context, session *DebugSession) error
	FindSession(ctx context.Context, sessionID string) (*DebugSession, error)
	UpdateSessionStatus(ctx context.Context, sessionID string, status DebugSessionStatus, completedAt *time.Time) (bool, error)
	AppendEvent(ctx context.Context, event *DebugEvent) error
	ListEvents(ctx context.Context, sessionID string, afterEventID int64) ([]*DebugEvent, error)
	FailInterruptedSessions(ctx context.Context, completedAt time.Time) (int64, error)
}
