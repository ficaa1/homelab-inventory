// Package plugin hosts compiled-in integrations and their declarative views.
package plugin

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"time"
)

type FieldType string

const (
	URL    FieldType = "url"
	Secret FieldType = "secret"
	Text   FieldType = "text"
	Number FieldType = "number"
	Bool   FieldType = "bool"
	Select FieldType = "select"
	// Textarea is multi-line text for action fields, such as a file to edit.
	// Its default may contain angle brackets; the dashboard sets it as a value.
	Textarea FieldType = "textarea"
)

type Field struct {
	Key         string    `json:"key"`
	Label       string    `json:"label"`
	Help        string    `json:"help,omitempty"`
	Type        FieldType `json:"type"`
	Required    bool      `json:"required,omitempty"`
	Default     any       `json:"default,omitempty"`
	Placeholder string    `json:"placeholder,omitempty"`
	Options     []Option  `json:"options,omitempty"`
	Group       string    `json:"group,omitempty"`
	// Hidden keeps a preset action value, such as a version hash, out of the
	// confirmation sheet. Every view that offers the action must preset it.
	Hidden bool `json:"hidden,omitempty"`
}
type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
}
type ViewRef struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Hidden bool   `json:"hidden,omitempty"`
}
type Tab struct {
	Title string    `json:"title"`
	Icon  string    `json:"icon"`
	Views []ViewRef `json:"views"`
	// Group puts tabs that share it behind one sidebar entry (for example
	// "media"), each tab a section of that page.
	Group string `json:"group,omitempty"`
}
type Manifest struct {
	Actions     []ActionSpec `json:"actions,omitempty"`
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Version     string       `json:"version"`
	Settings    []Field      `json:"settings"`
	Tab         *Tab         `json:"tab"`
}
type Config map[string]any

type Check struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}
type TestResult struct {
	OK      bool    `json:"ok"`
	Message string  `json:"message"`
	Checks  []Check `json:"checks"`
}
type Plugin interface {
	Manifest() Manifest
	Configure(Config) error
	Test(context.Context) TestResult
	View(context.Context, string, url.Values) (View, error)
	Close() error
}
type AlertSource interface {
	Alerts(context.Context) ([]Alert, error)
}

// OverviewSource contributes a small, redacted section to the opening
// dashboard view. Contributions are optional: the registry calls only enabled
// and ready plugins and drops a contribution that cannot be encoded safely.
type OverviewSource interface {
	Overview(context.Context) map[string]any
}
type ImageSource interface {
	Image(context.Context, string) (string, []byte, error)
}
type Alert struct{ Rule, Subject, Severity, Summary, Detail string }
type Host interface {
	HTTP() *http.Client
	CacheDir() string
	Logf(string, ...any)
	Now() time.Time
}

// Builtin binds a stable ID to a constructor; registration is explicit.
type Builtin struct {
	ID  string
	New func(Host) Plugin
}

// FieldError associates a rejected configuration with a form field.
type FieldError struct {
	Key     string
	Message string
}

func (e *FieldError) Error() string { return e.Message }

// ValidationError is safe to return to clients: values are never interpolated.
type ValidationError struct {
	Message string            `json:"error"`
	Fields  map[string]string `json:"fields"`
}

func (e *ValidationError) Error() string { return e.Message }

// UploadTarget describes one currently configured destination.
type UploadTarget struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Help     string   `json:"help,omitempty"`
	Accept   []string `json:"accept,omitempty"`
	MaxBytes int64    `json:"max_bytes"`
}
type UploadResult struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}
type Uploader interface {
	UploadTargets() []UploadTarget
	Upload(context.Context, string, string, int64, io.Reader) (UploadResult, error)
}
