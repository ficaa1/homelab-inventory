package fleet

import "time"

type policy struct {
	StaleSeconds *int64   `json:"stale_after_seconds"`
	WarnFree     *float64 `json:"disk_warn_free_ratio"`
	CritFree     *float64 `json:"disk_crit_free_ratio"`
	DueSoon      *int     `json:"trial_due_soon_days"`
}

// Zero is a valid threshold. An absent threshold cannot classify a host.
func (p *policy) complete() bool {
	return p != nil && p.StaleSeconds != nil && p.WarnFree != nil && p.CritFree != nil && p.DueSoon != nil
}

type hostCounts struct {
	Drift, Refused, Pending, Updates int
	Broken                           int `json:"broken_links"`
}
type disk struct {
	Total int64 `json:"total_bytes"`
	Free  int64 `json:"free_bytes"`
}
type contextCost struct {
	Harness string
	Skills  int `json:"model_invoked"`
	Chars   int `json:"description_chars"`
	Tokens  int `json:"tokens_estimate"`
}
type hostSummary struct {
	DeploymentState string `json:"deployment_state"`
	DeploymentError string `json:"deployment_error"`
	Desired         string `json:"desired_snapshot"`
	Applied         string `json:"applied_snapshot"`
	SkillCount      *int   `json:"skill_count"`
	Name            string
	ProfileSince    *time.Time `json:"profile_since"`
	Version         *string    `json:"fleet_version"`
	Seen            *time.Time `json:"last_seen_at"`
	Commit          *string    `json:"synced_commit"`
	Skipped         *string    `json:"sync_skipped"`
	Counts          *hostCounts
	Disk            *disk
	Cost            []contextCost `json:"context_cost"`
}
type hostEnvelope struct {
	envelope
	Head   string `json:"repo_head"`
	Policy *policy
}
type hostsResponse struct {
	hostEnvelope
	Hosts     []hostSummary
	Truncated bool
}
type trialDates struct{ Since, Ends, State string }
type overviewResponse struct {
	hostsResponse
	Trials []struct {
		trialDates
		Source    string
		Undecided int
	}
	Recent []struct {
		Action, State, Summary, Account string
		Created                         time.Time `json:"created_at"`
		Pending                         int       `json:"pending_hosts"`
	}
}
type hostResponse struct {
	hostEnvelope
	Host   hostSummary
	Report *report
}
type report struct {
	ManagedFiles []struct {
		Harness, Kind, Path, State string
	} `json:"managed_files"`
	Backups []struct {
		ID, Path string
		Created  time.Time `json:"created_at"`
	}
	Activity []struct {
		At      time.Time
		Summary string
	}
	Checkout *struct {
		SHA   string `json:"sha256"`
		Files []struct {
			Path, Status string
			Diff         *struct {
				Added   int `json:"lines_added"`
				Removed int `json:"lines_removed"`
			}
		}
	}
	OK    *int `json:"ok_count"`
	Items []struct {
		ID, Path, Harness, Kind, State, Detail string
		Forceable                              bool
		LiveHash                               string `json:"live_sha256"`
		Diff                                   *struct {
			Added   int `json:"lines_added"`
			Removed int `json:"lines_removed"`
		}
	}
	Providers []struct{ Harness, Provider, Endpoint string }
	Updates   []struct{ Component, Installed, Latest, Apply string }
	Requests  []struct {
		Item, State, Checkout string
		Requested             time.Time `json:"requested_at"`
	} `json:"force_requests"`
}

type source struct {
	Name, Origin string
	Removable    bool
	Defined      string `json:"defined_in"`
	Trial        *trialDates
	Counts       *skillCounts
}
type skillCounts struct{ Skills, Model int }
type hostUsage struct {
	Host    string
	Threads int
}
type installation struct {
	Host      string
	Installed bool
}
type skill struct {
	ID, Name, Mode string
	Editable       bool
	Source         *string
	ModeFrom       string `json:"mode_from"`
	DecidedAt      string `json:"decided_at"`
	Hosts          []installation
	Usage          *struct {
		Threads *int
		ByHost  []hostUsage `json:"by_host"`
	}
}
type skillsResponse struct {
	envelope
	Window    int `json:"usage_window_days"`
	Sources   []source
	OwnCounts *skillCounts `json:"own_counts"`
	Skills    []skill
	Truncated bool
}
type trial struct {
	trialDates
	Source string
	Hosts  []string
	Skills []struct {
		Name, Mode, Suggestion string
		Decided                bool
		Threads                *int
		ByHost                 []hostUsage `json:"by_host"`
	}
}
type trialsResponse struct {
	envelope
	Trials []trial
}
