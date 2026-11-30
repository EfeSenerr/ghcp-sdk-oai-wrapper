package copilot

import (
	"context"
	"sync"
	"time"

	"github.com/github/copilot-sdk/go/rpc"
)

// healthTimeout bounds a single health refresh.
const healthTimeout = 15 * time.Second

// Quota is one Copilot quota bucket (e.g. "premium_interactions", "chat").
type Quota struct {
	Entitlement         int64      `json:"entitlement"`
	Used                int64      `json:"used"`
	RemainingPercentage float64    `json:"remaining_percentage"`
	Unlimited           bool       `json:"unlimited"`
	Overage             float64    `json:"overage,omitempty"`
	ResetDate           *time.Time `json:"reset_date,omitempty"`
}

// Health is a snapshot of the Copilot runtime as seen by this server. Every
// field is best-effort: failures are reported in the error fields rather
// than failing the snapshot.
type Health struct {
	CheckedAt       time.Time        `json:"checked_at"`
	CLIVersion      string           `json:"cli_version,omitempty"`
	ProtocolVersion int              `json:"protocol_version,omitempty"`
	Authenticated   bool             `json:"authenticated"`
	Login           string           `json:"login,omitempty"`
	AuthType        string           `json:"auth_type,omitempty"`
	Host            string           `json:"host,omitempty"`
	AuthMessage     string           `json:"auth_message,omitempty"`
	Quota           map[string]Quota `json:"quota,omitempty"`
	ModelCount      int              `json:"model_count"`
	StatusError     string           `json:"status_error,omitempty"`
	AuthError       string           `json:"auth_error,omitempty"`
	QuotaError      string           `json:"quota_error,omitempty"`
}

type healthCache struct {
	mu         sync.Mutex
	snapshot   *Health
	modelCount int
}

// Health returns the cached health snapshot, refreshing it first when refresh
// is true or no snapshot exists yet.
func (c *Client) Health(ctx context.Context, refresh bool) Health {
	c.health.mu.Lock()
	if c.health.snapshot != nil && !refresh {
		h := *c.health.snapshot
		c.health.mu.Unlock()
		return h
	}
	c.health.mu.Unlock()
	return c.refreshHealth(ctx)
}

// StartHealthMonitor refreshes the health snapshot every interval until ctx
// is done.
func (c *Client) StartHealthMonitor(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		c.refreshHealth(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.refreshHealth(ctx)
			}
		}
	}()
}

func (c *Client) refreshHealth(ctx context.Context) Health {
	// The result is cached, so a caller's cancellation must not poison it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
	defer cancel()
	h := Health{CheckedAt: time.Now()}

	if status, err := c.inner.GetStatus(ctx); err != nil {
		h.StatusError = err.Error()
	} else {
		h.CLIVersion, h.ProtocolVersion = status.Version, status.ProtocolVersion
	}

	if auth, err := c.inner.GetAuthStatus(ctx); err != nil {
		h.AuthError = err.Error()
	} else {
		h.Authenticated = auth.IsAuthenticated
		h.Login = deref(auth.Login)
		h.AuthType = deref(auth.AuthType)
		h.Host = deref(auth.Host)
		h.AuthMessage = deref(auth.StatusMessage)
	}

	if h.Authenticated && c.inner.RPC != nil && c.inner.RPC.Account != nil {
		if q, err := c.inner.RPC.Account.GetQuota(ctx, &rpc.AccountGetQuotaRequest{}); err != nil {
			h.QuotaError = err.Error()
		} else if q != nil {
			h.Quota = map[string]Quota{}
			for name, s := range q.QuotaSnapshots {
				h.Quota[name] = Quota{
					Entitlement:         s.EntitlementRequests,
					Used:                s.UsedRequests,
					RemainingPercentage: s.RemainingPercentage,
					Unlimited:           s.IsUnlimitedEntitlement,
					Overage:             s.Overage,
					ResetDate:           s.ResetDate,
				}
			}
		}
	}

	c.health.mu.Lock()
	h.ModelCount = c.health.modelCount
	stored := h
	c.health.snapshot = &stored
	c.health.mu.Unlock()
	return h
}

func (c *Client) setModelCount(n int) {
	c.health.mu.Lock()
	c.health.modelCount = n
	if c.health.snapshot != nil {
		c.health.snapshot.ModelCount = n
	}
	c.health.mu.Unlock()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
