package tui

import (
	"errors"
	"strings"
	"testing"

	"go.kenn.io/kata/pkg/client/generated"
)

func TestCronNoticeBaselineAndGrouping(t *testing.T) {
	m := initialModel(Options{})
	m.scope.projectID = 12
	key := m.cronSeenKey()
	m.cronNotices = cronNoticeState{active: true, key: key, out: true}
	name := "nightly"
	run := func(uid, status string) generated.CronRun {
		return generated.CronRun{UID: uid, Status: status, JobName: &name}
	}
	m, cmd := m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{run("old", "failed")}})
	if cmd != nil || !m.cronNotices.baseline {
		t.Fatal("baseline must be silent")
	}
	m, cmd = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{run("old", "failed"), run("new1", "failed"), run("new2", "unknown")}})
	if cmd == nil || len(m.cronNotices.pending) != 2 {
		t.Fatal("new failures must be grouped")
	}
	m, _ = m.cronNoticeTick(cronNoticeTickMsg{key: key})
	if m.toast == nil || !strings.Contains(m.toast.text, "nightly (2)") {
		t.Fatalf("unexpected toast: %#v", m.toast)
	}
}

func TestCronNoticeCorrectionAndScope(t *testing.T) {
	m := initialModel(Options{})
	m.scope.projectID = 12
	key := m.cronSeenKey()
	m.cronNotices = cronNoticeState{active: true, key: key, out: true}
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, err: errors.New("offline")})
	if m.cronNotices.baseline {
		t.Fatal("failed read established baseline")
	}
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key})
	failure := generated.CronRun{UID: "run", Status: "failed"}
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{failure}})
	success := failure
	success.Status = "succeeded"
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{success}})
	if len(m.cronNotices.pending) != 0 {
		t.Fatal("correction must remove pending notice")
	}
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{failure}})
	if len(m.cronNotices.pending) != 1 {
		t.Fatal("corrected failure must be eligible again")
	}
	m.scopeGen++
	m, _ = m.cronNoticeTick(cronNoticeTickMsg{key: key})
	if m.toast != nil {
		t.Fatal("stale scope must not notify")
	}
}

func TestCronNoticeRetryAfterReadFailure(t *testing.T) {
	m := initialModel(Options{})
	m.scope.projectID = 12
	key := m.cronSeenKey()
	m.cronNotices = cronNoticeState{active: true, key: key, out: true}
	m, cmd := m.cronNoticeRead(cronNoticeReadMsg{key: key, err: errors.New("offline")})
	if cmd == nil || !m.cronNotices.dirty || !m.cronNotices.retrying || m.cronNotices.baseline {
		t.Fatal("failed baseline must schedule a retry without establishing baseline")
	}
	m = m.cronNoticeRetry(cronNoticeRetryMsg{key: key})
	if m.cronNotices.retrying || !m.cronNotices.dirty {
		t.Fatal("retry must release the pending read")
	}
	m.cronNotices.out = true
	m, cmd = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{{UID: "old", Status: "failed"}}})
	if cmd != nil || !m.cronNotices.baseline || m.cronNotices.retryDelay != 0 {
		t.Fatal("successful retry must silently establish baseline and reset backoff")
	}
	m, cmd = m.cronNoticeRead(cronNoticeReadMsg{key: key, err: errors.New("offline")})
	if cmd == nil || !m.cronNotices.baseline || !m.cronNotices.retrying {
		t.Fatal("failed refresh must retain baseline and schedule retry")
	}
	m.scopeGen++
	m = m.cronNoticeRetry(cronNoticeRetryMsg{key: key})
	if !m.cronNotices.retrying {
		t.Fatal("stale retry must not affect current state")
	}
}

func TestCronNoticeReconnectPreservesBaselineAndPending(t *testing.T) {
	m := initialModel(Options{})
	m.api = &cronReadTestAPI{}
	m.scope.projectID = 12
	key := m.cronSeenKey()
	m.cronNotices = cronNoticeState{active: true, key: key, out: true}
	old := generated.CronRun{UID: "old", Status: "failed"}
	pending := generated.CronRun{UID: "pending", Status: "failed"}
	during := generated.CronRun{UID: "during", Status: "failed"}
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{old}})
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{old, pending}})
	m.sseStatus = sseDisconnected
	m, _ = m.cronNoticeSync()
	if !m.cronNotices.baseline || len(m.cronNotices.pending) != 1 || !m.cronNotices.dirty {
		t.Fatal("disconnect must preserve state and request reconciliation")
	}
	m, _ = m.cronNoticeTick(cronNoticeTickMsg{key: key})
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key})
	if m.toast != nil || len(m.cronNotices.observed) != 2 {
		t.Fatal("stale messages must not alter state during outage")
	}
	m.sseStatus = sseConnected
	m, _ = m.cronNoticeSync()
	m, _ = m.cronNoticeRead(cronNoticeReadMsg{key: key})
	if len(m.cronNotices.observed) != 2 {
		t.Fatal("stale read after reconnect must be ignored")
	}
	m.cronNotices.dirty = false // the reconnect read was dispatched
	m, cmd := m.cronNoticeRead(cronNoticeReadMsg{key: key, epoch: m.cronNotices.epoch, runs: []generated.CronRun{old, pending, during}})
	if cmd == nil || len(m.cronNotices.pending) != 2 {
		t.Fatal("reconnect must reconcile pending and outage failures")
	}
	m, _ = m.cronNoticeTick(cronNoticeTickMsg{key: key, epoch: m.cronNotices.epoch})
	if m.toast == nil || !strings.Contains(m.toast.text, "during") || !strings.Contains(m.toast.text, "pending") {
		t.Fatalf("unexpected notice: %#v", m.toast)
	}
}

func TestCronNoticeEventIncludedInBaselineIsSilent(t *testing.T) {
	m := initialModel(Options{})
	m.scope.projectID = 12
	key := m.cronSeenKey()
	// An event received while the first read is in flight requires a follow-up.
	m.cronNotices = cronNoticeState{active: true, key: key, out: true, dirty: true}
	run := generated.CronRun{UID: "overlap", Status: "failed"}
	m, cmd := m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{run}})
	if cmd != nil || !m.cronNotices.dirty || !m.cronNotices.baseline {
		t.Fatal("first read must remain silent and retain the follow-up")
	}
	m.cronNotices.dirty = false // the follow-up was dispatched
	m, cmd = m.cronNoticeRead(cronNoticeReadMsg{key: key, runs: []generated.CronRun{run}})
	if cmd != nil || len(m.cronNotices.pending) != 0 {
		t.Fatal("failure absorbed by baseline must not generate a notice")
	}
}
