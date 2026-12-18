package manager

import (
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Foreground exec commands run under a POSIX sh wrapper that prints a random
// start marker carrying the command's PID (or process-group id when setsid or
// perl is available). On timeout or output-limit abort the whole process
// group is terminated over a secondary exec channel; the in-band channel
// Signal stays only as a fallback because OpenSSH frequently ignores it.
//
// The OpenSSH session process is its session leader, so kill -PGID reaches
// every child of the command; the PID-only fallback walks the process tree
// from the reported pid.

// pidKillGracePeriod is how long the timeout path waits for the command to
// exit after TERM before escalating to KILL.
const pidKillGracePeriod = 2 * time.Second

// buildKillScript builds a POSIX script that terminates the process (group)
// named by marker: TERM first, a short bounded wait, then KILL. For a PGID
// marker the negative pid is signalled (covering children), with a direct
// pid kill as fallback; for a PID marker the current process tree is
// snapshotted first so children are not missed after the parent exits.
func buildKillScript(marker startMarker) string {
	if marker.Kind == markerKindPGID {
		pid := marker.PID
		return fmt.Sprintf(
			"kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null || true\n"+
				"i=0\n"+
				"while kill -0 -%d 2>/dev/null || kill -0 %d 2>/dev/null; do\n"+
				"  [ \"$i\" -ge 10 ] && break\n"+
				"  i=$((i+1)); sleep 0.1\n"+
				"done\n"+
				"kill -KILL -%d 2>/dev/null || true\n"+
				"kill -KILL %d 2>/dev/null || true\n"+
				"exit 0\n",
			pid, pid, pid, pid, pid, pid,
		)
	}
	pid := marker.PID
	return fmt.Sprintf(
		"ids=%d\n"+
			"if command -v ps >/dev/null 2>&1 && command -v awk >/dev/null 2>&1; then\n"+
			"  found=$(ps -A -o pid=,ppid= 2>/dev/null | awk -v r=%d '%s')\n"+
			"  if [ -n \"$found\" ]; then ids=$found; fi\n"+
			"fi\n"+
			"for p in $ids; do kill -TERM \"$p\" 2>/dev/null || true; done\n"+
			"i=0\n"+
			"while :; do\n"+
			"  alive=0\n"+
			"  for p in $ids; do kill -0 \"$p\" 2>/dev/null && alive=1; done\n"+
			"  [ \"$alive\" -eq 0 ] && break\n"+
			"  [ \"$i\" -ge 10 ] && break\n"+
			"  i=$((i+1)); sleep 0.1\n"+
			"done\n"+
			"for p in $ids; do kill -KILL \"$p\" 2>/dev/null || true; done\n"+
			"exit 0\n",
		pid, pid, pidTreeAwk,
	)
}

// pidTreeAwk prints the root pid followed by its descendants from
// "pid ppid" input; rows with non-numeric fields (a header) are skipped.
const pidTreeAwk = `function walk(p,a,n,i){if(k[p]=="")return;n=split(k[p],a," ");for(i=1;i<=n;i++){print a[i];walk(a[i])}} {if($1~/^[0-9]+$/&&$2~/^[0-9]+$/)k[$2]=k[$2]" "$1} END{print r;walk(r)}`

// runRemoteScript runs a short POSIX script on a secondary exec channel via
// "sh -s" (stdin carries the script, so the login shell only sees sh -s) with
// a hard cap so a dying connection cannot stall the kill path.
func runRemoteScript(client *ssh.Client, script string) (string, error) {
	if client == nil {
		return "", fmt.Errorf("no ssh client")
	}
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader(script)

	type outcome struct {
		out []byte
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		out, err := sess.CombinedOutput("sh -s")
		done <- outcome{out, err}
	}()
	select {
	case o := <-done:
		return string(o.out), o.err
	case <-time.After(3 * time.Second):
		sess.Close()
		return "", fmt.Errorf("remote script timed out")
	}
}

// killRemoteCommand terminates a foreground exec command after a timeout or
// output-limit abort. Order: in-band SIGTERM (cheap), the marker-targeted
// TERM/KILL script (blocking at most ~1s), a short wait for the session to
// finish, then in-band SIGKILL and a final marker-targeted KILL.
func killRemoteCommand(client *ssh.Client, session *ssh.Session, marker startMarker, hasMarker bool, done <-chan error) {
	if session != nil {
		_ = session.Signal(ssh.SIGTERM)
	}
	if client != nil && hasMarker {
		_, _ = runRemoteScript(client, buildKillScript(marker))
	}
	if done != nil {
		select {
		case <-done:
			return
		case <-time.After(pidKillGracePeriod):
		}
	}
	if session != nil {
		_ = session.Signal(ssh.SIGKILL)
	}
	if client != nil && hasMarker {
		_, _ = runRemoteScript(client, buildKillScript(marker))
	}
}

// remoteCommandContext bundles what the timeout/limit paths need to kill the
// remote process group.
type remoteCommandContext struct {
	client  *ssh.Client
	session *ssh.Session
	tracker *markerTracker
	done    chan error
}

func (rc *remoteCommandContext) kill() {
	if rc == nil {
		return
	}
	var marker startMarker
	seen := false
	if rc.tracker != nil {
		marker, seen = rc.tracker.snapshot()
	}
	killRemoteCommand(rc.client, rc.session, marker, seen, rc.done)
}
