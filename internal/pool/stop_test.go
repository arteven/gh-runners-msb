package pool

import (
	"errors"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/msbprofile"
)

func TestStopReason(t *testing.T) {
	msg := "vm killed: uptime limit"
	info := func(s microsandbox.SandboxStatus, failure *string) *microsandbox.SandboxInfo {
		return &microsandbox.SandboxInfo{Status: s, LastFailureMessage: failure}
	}
	const hint = " (likely the plan's uptime cap; see GET /v1/quotas)"
	ran := 61*time.Minute + 400*time.Millisecond
	gone := &microsandbox.Error{Kind: microsandbox.ErrSandboxNotFound}

	for _, tc := range []struct {
		name string
		info *microsandbox.SandboxInfo
		err  error
		kind msbprofile.Kind
		want string
	}{
		{"not found, remote", nil, gone, msbprofile.Remote, "sandbox no longer exists after 1h1m0s" + hint},
		{"not found, local", nil, gone, msbprofile.Local, "sandbox no longer exists after 1h1m0s"},
		{"stopped with message", info(microsandbox.SandboxStatusStopped, &msg), nil, msbprofile.Remote, "sandbox stopped by the Backend after 1h1m0s: vm killed: uptime limit" + hint},
		{"crashed without message", info(microsandbox.SandboxStatusCrashed, nil), nil, msbprofile.Local, "sandbox crashed by the Backend after 1h1m0s"},
		{"running", info(microsandbox.SandboxStatusRunning, nil), nil, msbprofile.Remote, ""},
		{"info failed", nil, errors.New("boom"), msbprofile.Remote, ""},
		{"nothing at all", nil, nil, msbprofile.Remote, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopReason(tc.info, tc.err, ran, tc.kind); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
