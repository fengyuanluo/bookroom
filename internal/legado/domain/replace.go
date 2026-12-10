package domain

import (
	"context"
	"errors"

	"github.com/dlclark/regexp2"
)

const DefaultReplaceTimeoutMS int64 = 50

var (
	ErrEmptyPattern        = errors.New("replace pattern is required")
	ErrInvalidReplaceRegex = errors.New("replace regex is invalid")
)

// ReplaceRule defines a content or title cleanup rule.
type ReplaceRule struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Group              string `json:"group,omitempty"`
	Pattern            string `json:"pattern"`
	Replacement        string `json:"replacement"`
	Scope              string `json:"scope,omitempty"`
	ScopeTitle         bool   `json:"scopeTitle"`
	ScopeContent       bool   `json:"scopeContent"`
	ExcludeScope       string `json:"excludeScope,omitempty"`
	IsEnabled          bool   `json:"isEnabled"`
	IsRegex            bool   `json:"isRegex"`
	TimeoutMillisecond int64  `json:"timeoutMillisecond"`
	Order              int    `json:"order"`
}

// Validate validates a replacement rule, allowing regexp2 patterns (lookaround/backrefs) when IsRegex is true.
func (r ReplaceRule) Validate() error {
	if r.Pattern == "" {
		return ErrEmptyPattern
	}
	if r.IsRegex {
		if _, err := regexp2.Compile(r.Pattern, regexp2.None); err != nil {
			return errors.Join(ErrInvalidReplaceRegex, err)
		}
		if len(r.Pattern) > 0 && r.Pattern[len(r.Pattern)-1] == '|' && (len(r.Pattern) < 2 || r.Pattern[len(r.Pattern)-2] != '\\') {
			return ErrInvalidReplaceRegex
		}
	}
	return nil
}

// ValidTimeoutMillisecond returns the bounded regex timeout (50ms default/cap for safety).
func (r ReplaceRule) ValidTimeoutMillisecond() int64 {
	if r.TimeoutMillisecond <= 0 {
		return DefaultReplaceTimeoutMS
	}
	if r.TimeoutMillisecond > 5000 {
		return 5000
	}
	return r.TimeoutMillisecond
}

// ReplaceRuleFilter filters listed replacement rules.
type ReplaceRuleFilter struct {
	Page     int
	PageSize int
}

// ReplaceRuleTestRequest tests a replacement rule against sample text.
type ReplaceRuleTestRequest struct {
	Rule *ReplaceRule
	Text string
}

// ReplaceRuleTestResponse holds the output and timing of a replacement rule test.
type ReplaceRuleTestResponse struct {
	ElapsedMS int64
	Text      string
}

// ReplaceRuleRepository persists replacement rules.
type ReplaceRuleRepository interface {
	Save(ctx context.Context, rule *ReplaceRule) error
	FindByID(ctx context.Context, id int64) (*ReplaceRule, error)
	List(ctx context.Context, filter ReplaceRuleFilter) ([]*ReplaceRule, int, error)
	Delete(ctx context.Context, id int64) error
	FindEnabledByTitleScope(ctx context.Context, bookName, origin string) ([]*ReplaceRule, error)
	FindEnabledByContentScope(ctx context.Context, bookName, origin string) ([]*ReplaceRule, error)
}
