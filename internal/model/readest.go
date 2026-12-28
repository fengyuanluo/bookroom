package model

import "encoding/json"

// ReadestError is the JSON error payload used by Readest sync and storage routes.
type ReadestError struct {
	Error string `json:"error"`
}

// ReplicaErrorCode classifies a Readest replica CRDT sync rejection.
type ReplicaErrorCode string

// Canonical ReplicaErrorCode constants.
const (
	ReplicaErrAuth           ReplicaErrorCode = "AUTH"
	ReplicaErrClockSkew      ReplicaErrorCode = "CLOCK_SKEW"
	ReplicaErrSchemaTooNew   ReplicaErrorCode = "SCHEMA_TOO_NEW"
	ReplicaErrServer         ReplicaErrorCode = "SERVER"
	ReplicaErrUnknownKind    ReplicaErrorCode = "UNKNOWN_KIND"
	ReplicaErrUnsupportedAlg ReplicaErrorCode = "UNSUPPORTED_ALG"
	ReplicaErrValidation     ReplicaErrorCode = "VALIDATION"
)

// ReplicaError is the JSON error payload returned on Readest replica sync failures.
type ReplicaError struct {
	Code           ReplicaErrorCode `json:"code"`
	Error          string           `json:"error"`
	OffendingIndex *int             `json:"offendingIndex,omitempty"`
}

// ReadestBookIn is an incoming book sync record from Readest.
type ReadestBookIn struct {
	Author                 *string
	CoverHash              *string
	CoverUpdatedAt         *float64
	CreatedAt              *float64
	DeletedAt              *float64
	Format                 *string
	GroupId                *string
	GroupName              *string
	GroupUpdatedAt         *float64
	Hash                   string
	MetaHash               *string
	Metadata               json.RawMessage
	MetadataUpdatedAt      *float64
	OriginalFilename       *string
	PageCount              *int
	Progress               *[]float64
	ReadingStatus          *string
	ReadingStatusUpdatedAt *float64
	SourceTitle            *string
	Tags                   *[]string
	Title                  *string
	UpdatedAt              *float64
	UploadedAt             *float64
	AdditionalProperties   map[string]any
}

// ReadestBookRow is an outgoing book sync record returned to Readest.
type ReadestBookRow struct {
	Author                 string
	BookHash               string
	CoverHash              *string
	CoverUpdatedAt         *string
	CreatedAt              *string
	DeletedAt              *string
	Format                 string
	GroupId                *string
	GroupName              *string
	GroupUpdatedAt         *string
	MetaHash               *string
	Metadata               *string
	MetadataUpdatedAt      *string
	OriginalFilename       *string
	PageCount              *int
	Progress               *[]float64
	ReadingStatus          *string
	ReadingStatusUpdatedAt *string
	SourceTitle            *string
	SyncedAt               *string
	Tags                   *[]string
	Title                  string
	UpdatedAt              *string
	UploadedAt             *string
	UserId                 string
}

// ReadestConfigIn is an incoming book config sync record from Readest.
type ReadestConfigIn struct {
	BookHash             string          `json:"bookHash"`
	Location             *string         `json:"location,omitempty"`
	MetaHash             *string         `json:"metaHash,omitempty"`
	Progress             json.RawMessage `json:"progress,omitempty"`
	RsvpPosition         json.RawMessage `json:"rsvpPosition,omitempty"`
	SearchConfig         json.RawMessage `json:"searchConfig,omitempty"`
	TtsPacks             json.RawMessage `json:"ttsPacks,omitempty"`
	UpdatedAt            *float64        `json:"updatedAt"`
	ViewSettings         json.RawMessage `json:"viewSettings,omitempty"`
	Xpointer             *string         `json:"xpointer,omitempty"`
	AdditionalProperties map[string]any  `json:"-"`
}

// UnmarshalJSON decodes known ReadestConfigIn fields and preserves extra properties (such as deletedAt).
func (c *ReadestConfigIn) UnmarshalJSON(b []byte) error {
	type alias ReadestConfigIn
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	var rawMap map[string]any
	if err := json.Unmarshal(b, &rawMap); err != nil {
		return err
	}
	for _, k := range []string{
		"bookHash", "location", "metaHash", "progress", "rsvpPosition",
		"searchConfig", "ttsPacks", "updatedAt", "viewSettings", "xpointer",
	} {
		delete(rawMap, k)
	}
	if len(rawMap) > 0 {
		a.AdditionalProperties = rawMap
	}
	*c = ReadestConfigIn(a)
	return nil
}

// ReadestConfigRow is an outgoing book config sync record returned to Readest.
type ReadestConfigRow struct {
	BookHash     string
	CreatedAt    *string
	DeletedAt    *string
	Location     *string
	MetaHash     *string
	Progress     *string
	RsvpPosition *string
	SearchConfig *string
	TtsPacks     *string
	UpdatedAt    *string
	UserId       string
	ViewSettings *string
	Xpointer     *string
}

// ReadestNoteIn is an incoming annotation/note sync record from Readest.
type ReadestNoteIn struct {
	BookHash             string
	Cfi                  *string
	Color                *string
	CreatedAt            *float64
	Crosspoint           json.RawMessage
	DeletedAt            *float64
	Global               json.RawMessage
	Id                   string
	Ink                  json.RawMessage
	MetaHash             *string
	Note                 *string
	Page                 *float64
	Style                *string
	Text                 *string
	Type                 *string
	UpdatedAt            *float64
	Xpointer0            *string
	Xpointer1            *string
	AdditionalProperties map[string]any
}

// ReadestNoteRow is an outgoing annotation/note sync record returned to Readest.
type ReadestNoteRow struct {
	BookHash   string
	Cfi        *string
	Color      *string
	CreatedAt  *string
	Crosspoint json.RawMessage
	DeletedAt  *string
	Global     *bool
	Id         string
	Ink        json.RawMessage
	MetaHash   *string
	Note       *string
	Page       *float64
	Style      *string
	Text       *string
	Type       *string
	UpdatedAt  *string
	UserId     string
	Xpointer0  *string
	Xpointer1  *string
}

// ReadestStatBook represents a KOReader/Readest book stats record.
type ReadestStatBook struct {
	Authors     *string
	BookHash    string
	DeletedAt   *string
	DeletedAtMs *int64
	Title       *string
	UpdatedAt   *string
	UpdatedAtMs *int64
	UserId      *string
}

// ReadestStatPage represents a KOReader/Readest page-turn stats record.
type ReadestStatPage struct {
	BookHash    string
	DeletedAt   *string
	DeletedAtMs *int64
	Duration    float64
	Ext         json.RawMessage
	Page        float64
	StartTime   float64
	TotalPages  *float64
	UpdatedAt   *string
	UpdatedAtMs *int64
	UserId      *string
}

// ReadestPullResponse carries all records pulled by Readest sync.
type ReadestPullResponse struct {
	Books      []ReadestBookRow
	BooksTotal *int
	Configs    []ReadestConfigRow
	Notes      []ReadestNoteRow
	StatBooks  []ReadestStatBook
	StatPages  []ReadestStatPage
}

// ReadestPushRequest carries batches pushed by Readest sync.
type ReadestPushRequest struct {
	Books     *[]ReadestBookIn
	Configs   *[]ReadestConfigIn
	Notes     *[]ReadestNoteIn
	StatBooks *[]ReadestStatBook
	StatPages *[]ReadestStatPage
}

// ReadestPushResponse returns the authoritative merged records from Readest sync.
type ReadestPushResponse struct {
	Books   []ReadestBookRow
	Configs []ReadestConfigRow
	Notes   []ReadestNoteRow
}

// ReplicaCursor identifies a replica kind and optional HLC since cursor.
type ReplicaCursor struct {
	Kind  string
	Since *string
}

// ReplicaKey represents an encrypted replica salt/key record.
type ReplicaKey struct {
	Alg       string
	CreatedAt string
	Salt      string
	SaltId    string
}

// ReplicaRow represents an encrypted CRDT replica row.
type ReplicaRow struct {
	CreatedAt     *string
	DeletedAtTs   *string
	FieldsJsonb   json.RawMessage
	Kind          string
	ManifestJsonb json.RawMessage
	ModifiedAt    *string
	Reincarnation *string
	ReplicaId     string
	SchemaVersion int
	UpdatedAtTs   string
	UserId        string
}

// ReplicaPullResult bundles replica rows pulled for one kind.
type ReplicaPullResult struct {
	Kind string
	Rows []ReplicaRow
}

// StorageFile represents a stored user object in Readest storage.
type StorageFile struct {
	BookHash    *string
	CreatedAt   string
	FileKey     string
	FileSize    int64
	ReplicaId   *string
	ReplicaKind *string
	UpdatedAt   string
}

// StorageListResponse is a paginated list of stored user objects.
type StorageListResponse struct {
	Files      []StorageFile
	Page       int
	PageSize   int
	Total      int
	TotalPages int
}

// UploadUrlRequest requests a signed storage upload URL.
type UploadUrlRequest struct {
	BookHash    *string
	FileName    string
	FileSize    int64
	Media       *string
	ReplicaId   *string
	ReplicaKind *string
	Temp        *bool
}

// UploadUrlResponse returns a signed storage upload URL and optional download URL.
type UploadUrlResponse struct {
	DownloadUrl *string
	FileKey     *string
	Quota       *int64
	UploadUrl   string
	Usage       *int64
}

// VocabularyRowState classifies the learning status of a vocabulary word.
type VocabularyRowState string

// Canonical VocabularyRowState constants.
const (
	VocabularyStateLearning VocabularyRowState = "learning"
	VocabularyStateMastered VocabularyRowState = "mastered"
	VocabularyStateNone     VocabularyRowState = "none"
)

// VocabularyRow represents a single vocabulary sync entry.
type VocabularyRow struct {
	CreatedAt   int64
	DeletedAt   *int64
	Hint        *string
	Id          string
	Lang        string
	ModifiedAt  int64
	Occurrences []json.RawMessage
	State       VocabularyRowState
	UpdatedAt   string
	UserId      string
	Word        string
	WordKey     string
}

// VocabularyPushRequest carries vocabulary entries to merge.
type VocabularyPushRequest struct {
	Rows []json.RawMessage
}

// VocabularyPushResponse returns merged vocabulary entries and rejected IDs.
type VocabularyPushResponse struct {
	Rejected []string
	Rows     []VocabularyRow
}

// ReadestPullVocabularyParams holds query parameters for pulling vocabulary rows.
type ReadestPullVocabularyParams struct {
	SinceTs *string
	SinceId *string
	Limit   *string
}
