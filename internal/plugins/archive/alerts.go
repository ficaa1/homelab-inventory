package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

func (p *Integration) Alerts(ctx context.Context) ([]plugin.Alert, error) {
	status, raw, err := p.call(ctx, "GET", "/tiering?summary=1", nil)
	// Older services may return a plain-text 404.
	if status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var view struct {
		Configured *bool `json:"configured"`
		Job        *struct {
			Kind, Title, Phase string
			ID                 int
		} `json:"job"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &view) != nil || view.Configured == nil {
		return nil, errors.New("Auto-move unavailable")
	}
	j := view.Job
	if !*view.Configured || j == nil || j.Phase != "halted" {
		return nil, nil
	}
	title := j.Title
	if p.token != "" {
		title = strings.ReplaceAll(title, p.token, "[redacted]")
	}
	return []plugin.Alert{{Rule: "tiering.halted", Subject: fmt.Sprintf("%s:%d", j.Kind, j.ID), Severity: "warning", Summary: "Auto-move stopped for " + title}}, nil
}
