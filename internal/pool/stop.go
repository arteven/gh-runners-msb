package pool

import (
	"context"
	"fmt"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/msbprofile"
)

// stopProbeTimeout bounds the Info call after an abnormal Runner end.
const stopProbeTimeout = 10 * time.Second

// probeStop asks the Backend why sb ended, before the Slot destroys it. It
// returns "" when it learns nothing; the caller then keeps its plain message.
func (p *runner) probeStop(sb *microsandbox.Sandbox, ran time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), stopProbeTimeout)
	defer cancel()
	info, err := sb.Info(ctx)
	return stopReason(info, err, ran, p.cfg.Backend.Kind)
}

// stopReason turns the result of sb.Info into a sentence saying the sandbox
// was stopped by the Backend, or "" when it was still running or Info failed.
//
// An ephemeral sandbox is removed once it is terminal, so "not found" is the
// expected shape of a plan uptime-cap kill on remote. The SDK has no named
// reason for it, hence the hedged hint.
func stopReason(info *microsandbox.SandboxInfo, err error, ran time.Duration, kind msbprofile.Kind) string {
	ran = ran.Round(time.Second)
	var reason string
	switch {
	case err != nil && microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound):
		reason = fmt.Sprintf("sandbox no longer exists after %s", ran)
	case err != nil || info == nil:
		return ""
	case info.Status == microsandbox.SandboxStatusStopped || info.Status == microsandbox.SandboxStatusCrashed:
		reason = fmt.Sprintf("sandbox %s by the Backend after %s", info.Status, ran)
		if info.LastFailureMessage != nil && *info.LastFailureMessage != "" {
			reason += ": " + *info.LastFailureMessage
		}
	default:
		return ""
	}
	if kind == msbprofile.Remote {
		reason += " (likely the plan's uptime cap; see GET /v1/quotas)"
	}
	return reason
}
