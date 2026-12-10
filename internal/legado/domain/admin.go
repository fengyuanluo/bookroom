package domain

// DryRunResult describes the preview outcome of a mutating administrative operation.
type DryRunResult struct {
	Action        string
	AffectedCount int
	DryRun        bool
	Items         []string
	Summary       string
}

// BookSourceLoginState describes the persisted login configuration and status for a book source.
type BookSourceLoginState struct {
	SourceID    string
	HasLoginUI  bool
	HasLoginURL bool
	LoggedIn    bool
	LoginInfo   map[string]string
	LoginHeader map[string]string
}

// ImportOptions controls conflict handling and grouping during book source import.
type ImportOptions struct {
	GroupMode           string
	GroupName           string
	KeepExistingEnabled bool
	KeepExistingGroup   bool
	KeepExistingName    bool
	UpdatePolicy        string
}

// ImportBookSourcesRequest supplies raw payload or remote URL for importing book sources.
type ImportBookSourcesRequest struct {
	Options   *ImportOptions
	Payload   any
	RemoteURL string
}

// ImportBookSourceItemResult describes the outcome for a single imported book source item.
type ImportBookSourceItemResult struct {
	SourceID       string
	BookSourceURL  string
	BookSourceName string
	Status         string
	Message        string
}

// ImportBookSourcesResult summarizes a book source import operation.
type ImportBookSourcesResult struct {
	Added   int
	DryRun  bool
	Failed  int
	Items   []ImportBookSourceItemResult
	Skipped int
	Updated int
}

// BatchBookSourcesRequest describes a bulk mutation across book sources.
type BatchBookSourcesRequest struct {
	Action    string
	GroupName string
	Orders    []SourceOrder
	SourceIDs []string
}

// BatchBookSourcesResponse summarizes a bulk book source operation.
type BatchBookSourcesResponse struct {
	Action        string
	AffectedCount int
	DryRun        bool
}
