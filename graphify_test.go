package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGraphifyPersistsIntentBeforeCreateAndOnlyOneInspectPerTick(t *testing.T) {
	client := &fakeGraphifyClient{}
	var snapshots []State
	graph := NewGraphify(client, func(state State) error {
		snapshots = append(snapshots, cloneState(state))
		return nil
	}, func() int64 { return 100 }, nil)
	state := State{"repo": map[string]any{"target": int64(1)}}
	graph.Tick(state)
	calls := client.callSnapshot()
	if len(calls) == 0 || calls[0] != "container" {
		t.Fatalf("refresh did not start after durable intent: calls=%v", calls)
	}
	if len(snapshots) < 2 || nestedString(snapshots[0], "graphify", "attempt", "phase") != "pre_create" {
		t.Fatalf("attempt intent was not saved before external create: %#v", snapshots)
	}
	client.inspection = ExecInspection{Running: true}
	before := len(client.callSnapshot())
	graph.Tick(state)
	calls = client.callSnapshot()
	if countString(calls[before:], "inspect") != 1 {
		t.Fatalf("cycle must inspect persisted ID at most once: %v", calls[before:])
	}
	if countString(calls[before:], "create") != 0 {
		t.Fatalf("running attempt was replaced: %v", calls[before:])
	}
}

func TestGraphifyFailedPersistenceSuppressesExternalSideEffect(t *testing.T) {
	client := &fakeGraphifyClient{}
	graph := NewGraphify(client, func(State) error { return errors.New("disk path secret") }, func() int64 { return 100 }, nil)
	state := State{"repo": map[string]any{"target": int64(1)}}
	graph.Tick(state)
	if calls := client.callSnapshot(); len(calls) != 0 {
		t.Fatalf("Docker call happened without durable intent: %v", calls)
	}
}

func TestGraphifyUninspectableSavedIDBlocksReplacementIndefinitely(t *testing.T) {
	client := &fakeGraphifyClient{inspectErr: errors.New("private endpoint response")}
	state := savedAttemptState("abcdef012345")
	graph := NewGraphify(client, func(State) error { return nil }, func() int64 { return 1_000_000 }, nil)
	for range 4 {
		graph.Tick(state)
	}
	calls := client.callSnapshot()
	if countString(calls, "create") != 0 || countString(calls, "start") != 0 {
		t.Fatalf("ambiguous saved ID was replayed/replaced: %v", calls)
	}
	if nestedString(state, "graphify", "attempt", "exec_id") != "abcdef012345" {
		t.Fatalf("uninspectable attempt was discarded: %#v", state)
	}
}

func TestGraphifyRecoveredExecIsInspectedNeverReattached(t *testing.T) {
	client := &fakeGraphifyClient{inspection: ExecInspection{Running: false, ExitCode: intPtr(0)}}
	state := savedAttemptState("abcdef012345")
	graph := NewGraphify(client, func(State) error { return nil }, func() int64 { return 500 }, nil)
	graph.Tick(state)
	calls := client.callSnapshot()
	if countString(calls, "inspect") != 1 || countString(calls, "start") != 0 || countString(calls, "create") != 0 {
		t.Fatalf("recovered ID must be inspected only: %v", calls)
	}
	if graphAttempt(state) != nil || nestedInt(state, "repo", "completed") != 1 {
		t.Fatalf("successful recovered exec did not acknowledge snapshot: %#v", state)
	}
}

func TestGraphifyFailurePersistsCappedRetryStateWithoutRawDiagnostics(t *testing.T) {
	client := &fakeGraphifyClient{inspection: ExecInspection{ExitCode: intPtr(7)}}
	state := savedAttemptState("abcdef012345")
	var logs strings.Builder
	graph := NewGraphify(client, func(State) error { return nil }, func() int64 { return 1_000 }, &logs)
	graph.Tick(state)
	if nestedInt(state, "repo", "failures") != 1 || nestedInt(state, "repo", "retry_due") != 1_060 {
		t.Fatalf("failure retry state incorrect: %#v", state)
	}
	if strings.Contains(logs.String(), "private/path") || strings.Contains(logs.String(), "graphify raw output") {
		t.Fatalf("raw diagnostic disclosed: %s", logs.String())
	}
	if RetryDelay(0) != 60 || RetryDelay(1) != 60 || RetryDelay(2) != 120 || RetryDelay(6) != 1_800 || RetryDelay(20) != 1_800 {
		t.Fatalf("retry backoff changed: 0=%d 1=%d 2=%d 6=%d 20=%d", RetryDelay(0), RetryDelay(1), RetryDelay(2), RetryDelay(6), RetryDelay(20))
	}
}

func TestGraphifySameIDRetryRequiresExpiredPersistedGateAnd409Reconciliation(t *testing.T) {
	client := &fakeGraphifyClient{inspection: ExecInspection{Running: false}}
	state := savedAttemptState("abcdef012345")
	graph := NewGraphify(client, func(State) error { return nil }, func() int64 { return 99 }, nil)
	graph.Tick(state)
	calls := client.callSnapshot()
	if countString(calls, "start") != 0 {
		t.Fatalf("exec restarted before persisted retry gate: %v", calls)
	}
	graph.now = func() int64 { return 100 }
	client.startStatus = 409
	graph.Tick(state)
	select {
	case <-graph.worker.Done():
	case <-time.After(time.Second):
		t.Fatal("same-ID start worker did not finish")
	}
	calls = client.callSnapshot()
	if countString(calls, "start") != 1 || countString(calls, "inspect") != 2 || countString(calls, "create") != 0 {
		t.Fatalf("expired retry must start only the saved ID after inspect: %v", calls)
	}
	client.inspection = ExecInspection{Running: true}
	graph.Tick(state)
	calls = client.callSnapshot()
	if countString(calls, "inspect") != 3 || countString(calls, "start") != 1 || countString(calls, "create") != 0 {
		t.Fatalf("409 was not reconciled by a later inspect of the same ID: %v", calls)
	}
	if nestedString(state, "graphify", "attempt", "exec_id") != "abcdef012345" {
		t.Fatalf("same-ID retry changed persisted ID: %#v", state)
	}
}

func TestGraphifyTerminalSaveFailureRetainsAttemptAndDefersCompletion(t *testing.T) {
	client := &fakeGraphifyClient{inspection: ExecInspection{ExitCode: intPtr(0)}}
	failTerminalSave := true
	graph := NewGraphify(client, func(state State) error {
		if graphAttempt(state) == nil && nestedInt(state, "repo", "completed") == 1 && failTerminalSave {
			failTerminalSave = false
			return errors.New("persistence failed")
		}
		return nil
	}, func() int64 { return 100 }, nil)
	state := savedAttemptState("abcdef012345")
	graph.Tick(state)
	if graphAttempt(state) == nil {
		t.Fatal("failed terminal persistence released durable attempt")
	}
	graph.Tick(state)
	calls := client.callSnapshot()
	if countString(calls, "create") != 0 || nestedInt(state, "repo", "completed") != 1 {
		t.Fatalf("terminal retry created a replacement or lost completion: %#v calls=%v", state, calls)
	}
}

type fakeGraphifyClient struct {
	mu                sync.Mutex
	calls             []string
	inspection        ExecInspection
	inspectErr        error
	inspections       []ExecInspection
	inspectErrs       []error
	inspectIndex      int
	containerErr      error
	createID          string
	startStatus       int
	startEntered      chan struct{}
	startRelease      chan struct{}
	honorStartContext bool
	captureCancelled  chan struct{}
	startExit         string
}

func (c *fakeGraphifyClient) recordCall(call string) {
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
}

func (c *fakeGraphifyClient) callSnapshot() []string {
	c.mu.Lock()
	calls := append([]string(nil), c.calls...)
	c.mu.Unlock()
	return calls
}

func (c *fakeGraphifyClient) ContainerID(context.Context) (string, error) {
	c.recordCall("container")
	return "container-id", c.containerErr
}
func (c *fakeGraphifyClient) ExecCreate(context.Context, string, []string, []string) (string, error) {
	c.recordCall("create")
	if c.createID != "" {
		return c.createID, nil
	}
	return "abcdef012345", nil
}
func (c *fakeGraphifyClient) ExecStart(ctx context.Context, _ string) error {
	c.recordCall("start")
	if c.startEntered != nil {
		close(c.startEntered)
		if c.honorStartContext {
			select {
			case <-c.startRelease:
				c.startExit = "released"
				return nil
			case <-ctx.Done():
				c.startExit = "cancelled"
				if c.captureCancelled != nil {
					close(c.captureCancelled)
				}
				return ctx.Err()
			}
		}
		<-c.startRelease
	}
	if c.startStatus == 409 {
		return &DockerAPIError{StatusCode: 409}
	}
	return nil
}
func (c *fakeGraphifyClient) ExecInspect(context.Context, string) (ExecInspection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, "inspect")
	index := c.inspectIndex
	c.inspectIndex++
	inspection, err := c.inspection, c.inspectErr
	if index < len(c.inspections) {
		inspection = c.inspections[index]
	}
	if index < len(c.inspectErrs) {
		err = c.inspectErrs[index]
	}
	return inspection, err
}

func (c *fakeGraphifyClient) setInspectScript(errs []error, inspections []ExecInspection) {
	c.mu.Lock()
	c.inspectErrs = errs
	c.inspections = inspections
	c.inspectIndex = 0
	c.mu.Unlock()
}

func savedAttemptState(id string) State {
	return State{
		"repo": map[string]any{"target": int64(1)},
		"graphify": map[string]any{"attempt": map[string]any{
			"phase": "pre_start", "start_requested": true, "exec_id": id,
			"container_id": "container-id", "fallback_deadline": int64(100),
			"snapshot": map[string]any{"repo": int64(1)},
		}},
	}
}

func nestedMap(root State, keys ...string) map[string]any {
	var value any = map[string]any(root)
	for _, key := range keys {
		parent, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = parent[key]
	}
	result, _ := value.(map[string]any)
	return result
}
func nestedString(root State, keys ...string) string {
	var value any = map[string]any(root)
	for _, key := range keys {
		parent, ok := value.(map[string]any)
		if !ok {
			return ""
		}
		value = parent[key]
	}
	result, _ := value.(string)
	return result
}
func nestedInt(root State, keys ...string) int64 {
	var value any = map[string]any(root)
	for _, key := range keys {
		parent, ok := value.(map[string]any)
		if !ok {
			return 0
		}
		value = parent[key]
	}
	number, _ := numberValue(value)
	return number
}
func setAttemptValue(state State, key string, value any) {
	attempt := graphAttempt(state)
	attempt[key] = value
}
func intPtr(value int) *int { return &value }
func countString(values []string, want string) int {
	count := 0
	for _, value := range values {
		if value == want {
			count++
		}
	}
	return count
}
func cloneState(state State) State {
	encoded, _ := json.Marshal(state)
	var clone State
	_ = json.Unmarshal(encoded, &clone)
	return clone
}
func TestGraphifyCorroborated404RetiresAttempt(t *testing.T) {
	client := &fakeGraphifyClient{
		inspectErrs: []error{
			&DockerAPIError{StatusCode: 404},
			&DockerAPIError{StatusCode: 404},
		},
	}
	state := savedAttemptState("abcdef012345")
	var saved []State
	var logs strings.Builder
	graph := NewGraphify(client, func(state State) error {
		saved = append(saved, cloneStateValue(state))
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	want := State{
		"repo": map[string]any{"target": int64(1), "failures": int64(1), "retry_due": int64(160)},
		"graphify": map[string]any{},
	}
	if len(saved) != 1 || !reflect.DeepEqual(saved[0], want) {
		t.Fatalf("retirement saves = %#v, want exactly one save of %#v", saved, want)
	}
	if !reflect.DeepEqual(state, want) {
		t.Fatalf("retired State = %#v, want %#v", state, want)
	}
	assertGraphifyCallCounts(t, client, 2, 1, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
	assertGraphifyEventFields(t, lost, map[string]any{
		"status": float64(404), "repos": []any{"repo"}, "retry_delay": float64(60),
	})
}

func TestGraphifyLegacyAttemptsRetireWithoutSnapshotAttribution(t *testing.T) {
	for _, test := range []struct {
		name        string
		id          string
		emptySnap   bool
		corroborate bool
	}{
		{name: "missing_snapshot_404", id: "abcdef012345", corroborate: true},
		{name: "empty_snapshot_404", id: "abcdef012345", emptySnap: true, corroborate: true},
		{name: "missing_snapshot_invalid_id", id: "not-docker-shaped"},
		{name: "empty_snapshot_invalid_id", id: "not-docker-shaped", emptySnap: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := map[string]any{"exec_id": test.id}
			if test.emptySnap {
				attempt["snapshot"] = map[string]any{}
			}
			state := State{
				"repo":     map[string]any{"target": int64(1)},
				"graphify": map[string]any{"attempt": attempt},
			}
			client := &fakeGraphifyClient{}
			if test.corroborate {
				client.setInspectScript(
					[]error{&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404}},
					nil,
				)
			}
			var saved []State
			var logs strings.Builder
			graph := NewGraphify(client, func(state State) error {
				saved = append(saved, cloneStateValue(state))
				return nil
			}, func() int64 { return 100 }, &logs)

			graph.Tick(state)

			want := State{
				"repo":     map[string]any{"target": int64(1)},
				"graphify": map[string]any{},
			}
			if len(saved) != 1 || !reflect.DeepEqual(saved[0], want) {
				t.Fatalf("retirement saves = %#v, want exactly one save of %#v", saved, want)
			}
			if !reflect.DeepEqual(state, want) {
				t.Fatalf("retired State = %#v, want %#v", state, want)
			}
			if _, exists := stateEntryMap(state, "repo")["failures"]; exists {
				t.Fatalf("legacy retirement attributed failures: %#v", state)
			}
			if _, exists := stateEntryMap(state, "repo")["retry_due"]; exists {
				t.Fatalf("legacy retirement wrote retry_due: %#v", state)
			}
			wantInspects, wantContainers := 0, 0
			if test.corroborate {
				wantInspects, wantContainers = 2, 1
			}
			assertGraphifyCallCounts(t, client, wantInspects, wantContainers, 0, 0)
			events := decodeGraphifyLogs(t, logs.String())
			lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
			wantFields := map[string]any{"repos": []any{}, "retry_delay": float64(0)}
			if test.corroborate {
				wantFields["status"] = float64(404)
			} else {
				wantFields["reason"] = "invalid_saved_id"
			}
			assertGraphifyEventFields(t, lost, wantFields)
		})
	}
}

func TestGraphifyNegotiation404RetainsAttempt(t *testing.T) {
	for _, test := range []struct {
		name        string
		containerErr error
	}{
		{name: "transport_error", containerErr: errors.New("private endpoint response")},
		{name: "container_404", containerErr: &DockerAPIError{StatusCode: 404}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeGraphifyClient{
				inspectErrs: []error{&DockerAPIError{StatusCode: 404}},
				containerErr: test.containerErr,
			}
			state := savedAttemptState("abcdef012345")
			before := cloneStateValue(state)
			beforeBytes, _ := json.Marshal(state)
			saves := 0
			var logs strings.Builder
			graph := NewGraphify(client, func(State) error {
				saves++
				return nil
			}, func() int64 { return 100 }, &logs)

			graph.Tick(state)

			afterBytes, _ := json.Marshal(state)
			if saves != 0 || !reflect.DeepEqual(state, before) || !reflect.DeepEqual(afterBytes, beforeBytes) {
				t.Fatalf("uncorroborated 404 changed saved State: saves=%d state=%#v", saves, state)
			}
			if nestedString(state, "graphify", "attempt", "exec_id") != "abcdef012345" {
				t.Fatalf("saved exec ID changed: %#v", state)
			}
			assertGraphifyCallCounts(t, client, 1, 1, 0, 0)
			events := decodeGraphifyLogs(t, logs.String())
			unresolved := requireGraphifyOutcome(t, events, "unresolved_exec", 1)
			assertGraphifyEventFields(t, unresolved, map[string]any{"status": float64(404)})
			requireGraphifyOutcome(t, events, "exec_lost", 0)
		})
	}
}

func TestGraphifyCorroboratedReinspectDivergenceRetainsAttempt(t *testing.T) {
	client := &fakeGraphifyClient{
		inspectErrs: []error{&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 500}},
	}
	state := savedAttemptState("abcdef012345")
	before := cloneStateValue(state)
	var logs strings.Builder
	graph := NewGraphify(client, func(State) error {
		t.Fatal("divergent re-inspection unexpectedly persisted state")
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	if !reflect.DeepEqual(state, before) {
		t.Fatalf("divergent re-inspection retired attempt: %#v", state)
	}
	assertGraphifyCallCounts(t, client, 2, 1, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	unresolved := requireGraphifyOutcome(t, events, "unresolved_exec", 1)
	assertGraphifyEventFields(t, unresolved, map[string]any{"status": float64(500)})
	requireGraphifyOutcome(t, events, "exec_lost", 0)
}

func TestGraphifyCorroboratedReinspectRunningRetainsAttempt(t *testing.T) {
	client := &fakeGraphifyClient{
		inspectErrs:  []error{&DockerAPIError{StatusCode: 404}, nil},
		inspections: []ExecInspection{{}, {Running: true}},
	}
	state := savedAttemptState("abcdef012345")
	before := cloneStateValue(state)
	var logs strings.Builder
	graph := NewGraphify(client, func(State) error {
		t.Fatal("successful re-inspection unexpectedly persisted state")
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	if !reflect.DeepEqual(state, before) {
		t.Fatalf("running re-inspection retired attempt: %#v", state)
	}
	assertGraphifyCallCounts(t, client, 2, 1, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	requireGraphifyOutcome(t, events, "exec_running", 1)
	requireGraphifyOutcome(t, events, "exec_lost", 0)
}

func TestGraphifyInvalidSavedIDRetiresAttempt(t *testing.T) {
	state := savedAttemptState("not-docker-shaped")
	var saved []State
	var logs strings.Builder
	client := &fakeGraphifyClient{}
	graph := NewGraphify(client, func(state State) error {
		saved = append(saved, cloneStateValue(state))
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	want := State{
		"repo":     map[string]any{"target": int64(1), "failures": int64(1), "retry_due": int64(160)},
		"graphify": map[string]any{},
	}
	if len(saved) != 1 || !reflect.DeepEqual(saved[0], want) || !reflect.DeepEqual(state, want) {
		t.Fatalf("invalid ID retirement saves/state = %#v / %#v, want %#v", saved, state, want)
	}
	assertGraphifyCallCounts(t, client, 0, 0, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
	assertGraphifyEventFields(t, lost, map[string]any{
		"reason": "invalid_saved_id", "repos": []any{"repo"}, "retry_delay": float64(60),
	})
}

func TestGraphifyMalformedCreatedIDRetiresAttempt(t *testing.T) {
	client := &fakeGraphifyClient{createID: "not-docker-shaped"}
	state := State{"repo": map[string]any{"target": int64(1)}}
	var saved []State
	var logs strings.Builder
	graph := NewGraphify(client, func(state State) error {
		saved = append(saved, cloneStateValue(state))
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	want := State{
		"repo":     map[string]any{"target": int64(1), "failures": int64(1), "retry_due": int64(160)},
		"graphify": map[string]any{},
	}
	if len(saved) != 3 {
		t.Fatalf("save count = %d, want pre-create, create-success, and retirement saves: %#v", len(saved), saved)
	}
	if nestedString(saved[0], "graphify", "attempt", "phase") != "pre_create" ||
		nestedString(saved[1], "graphify", "attempt", "exec_id") != "not-docker-shaped" {
		t.Fatalf("create intent/save sequence = %#v", saved)
	}
	if !reflect.DeepEqual(saved[2], want) || !reflect.DeepEqual(state, want) {
		t.Fatalf("malformed ID retirement = %#v, want %#v", state, want)
	}
	assertGraphifyCallCounts(t, client, 0, 1, 1, 0)
	events := decodeGraphifyLogs(t, logs.String())
	lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
	assertGraphifyEventFields(t, lost, map[string]any{
		"reason": "invalid_saved_id", "repos": []any{"repo"}, "retry_delay": float64(60),
	})
}

func TestGraphifyInspect500RemainsPinned(t *testing.T) {
	client := &fakeGraphifyClient{inspectErr: &DockerAPIError{StatusCode: 500}}
	state := savedAttemptState("abcdef012345")
	before := cloneStateValue(state)
	saves := 0
	var logs strings.Builder
	graph := NewGraphify(client, func(State) error {
		saves++
		return nil
	}, func() int64 { return 100 }, &logs)

	graph.Tick(state)

	if saves != 0 || !reflect.DeepEqual(state, before) ||
		nestedString(state, "graphify", "attempt", "exec_id") != "abcdef012345" {
		t.Fatalf("500 inspect changed saved attempt: saves=%d state=%#v", saves, state)
	}
	assertGraphifyCallCounts(t, client, 1, 0, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	unresolved := requireGraphifyOutcome(t, events, "unresolved_exec", 1)
	assertGraphifyEventFields(t, unresolved, map[string]any{"status": float64(500)})
	requireGraphifyOutcome(t, events, "exec_lost", 0)
}

func TestGraphifyRetirementPersistenceFailureRollsBackAndRecovers(t *testing.T) {
	client := &fakeGraphifyClient{
		inspectErrs: []error{
			&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404},
			&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404},
		},
	}
	failRetirement := true
	saves := 0
	var logs strings.Builder
	graph := NewGraphify(client, func(state State) error {
		saves++
		if graphAttempt(state) == nil && failRetirement {
			failRetirement = false
			return errors.New("private persistence secret")
		}
		return nil
	}, func() int64 { return 100 }, &logs)
	state := savedAttemptState("abcdef012345")
	before := cloneStateValue(state)
	beforeBytes, _ := json.Marshal(state)

	graph.Tick(state)

	afterBytes, _ := json.Marshal(state)
	if !reflect.DeepEqual(state, before) || !reflect.DeepEqual(afterBytes, beforeBytes) {
		t.Fatalf("failed retirement save did not roll back byte-identically: %#v", state)
	}
	if _, exists := stateEntryMap(state, "repo")["failures"]; exists {
		t.Fatalf("failed retirement wrote failures: %#v", state)
	}
	if _, exists := stateEntryMap(state, "repo")["retry_due"]; exists {
		t.Fatalf("failed retirement wrote retry_due: %#v", state)
	}
	firstEvents := decodeGraphifyLogs(t, logs.String())
	persistFailure := requireGraphifyOutcome(t, firstEvents, "persist_failure", 1)
	assertGraphifyEventFields(t, persistFailure, map[string]any{"not_persisted": true})
	requireGraphifyOutcome(t, firstEvents, "exec_lost", 0)

	graph.Tick(state)

	want := State{
		"repo":     map[string]any{"target": int64(1), "failures": int64(1), "retry_due": int64(160)},
		"graphify": map[string]any{},
	}
	if saves != 2 || !reflect.DeepEqual(state, want) {
		t.Fatalf("recovered retirement saves/state = %d / %#v, want 2 / %#v", saves, state, want)
	}
	assertGraphifyCallCounts(t, client, 4, 2, 0, 0)
	events := decodeGraphifyLogs(t, logs.String())
	requireGraphifyOutcome(t, events, "persist_failure", 1)
	lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
	assertGraphifyEventFields(t, lost, map[string]any{
		"status": float64(404), "repos": []any{"repo"}, "retry_delay": float64(60),
	})
}

func TestGraphifyRetirementDoesNotRepeatAndCreatesWhenDue(t *testing.T) {
	client := &fakeGraphifyClient{
		inspectErrs: []error{&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404}},
		createID:    "111111111111",
	}
	now := int64(100)
	state := savedAttemptState("abcdef012345")
	var logs strings.Builder
	graph := NewGraphify(client, nil, func() int64 { return now }, &logs)

	graph.Tick(state)
	for range 4 {
		graph.Tick(state)
	}
	events := decodeGraphifyLogs(t, logs.String())
	requireGraphifyOutcome(t, events, "exec_lost", 1)
	requireGraphifyOutcome(t, events, "unresolved_exec", 0)
	assertGraphifyCallCounts(t, client, 2, 1, 0, 0)
	if nestedInt(state, "repo", "retry_due") != 160 {
		t.Fatalf("retirement retry_due = %d, want 160", nestedInt(state, "repo", "retry_due"))
	}

	now = 160
	graph.Tick(state)
	if graph.worker != nil {
		select {
		case <-graph.worker.Done():
		case <-time.After(time.Second):
			t.Fatal("fresh capture worker did not finish")
		}
	}
	assertGraphifyCallCounts(t, client, 2, 2, 1, 1)
	finalEvents := decodeGraphifyLogs(t, logs.String())
	requireGraphifyOutcome(t, finalEvents, "exec_lost", 1)
	requireGraphifyOutcome(t, finalEvents, "unresolved_exec", 0)
}

func TestGraphifyRetirementCancelsCaptureWorker(t *testing.T) {
	t.Run("persisted_retirement_cancels_before_release", func(t *testing.T) {
		client := &fakeGraphifyClient{
			startEntered:     make(chan struct{}),
			startRelease:     make(chan struct{}),
			honorStartContext: true,
			captureCancelled: make(chan struct{}),
		}
		defer releaseGraphifyStart(client)
		state := savedAttemptState("abcdef012345")
		var saved []State
		var logs strings.Builder
		graph := NewGraphify(client, func(state State) error {
			saved = append(saved, cloneStateValue(state))
			return nil
		}, func() int64 { return 100 }, &logs)

		graph.Tick(state)
		waitGraphifySignal(t, client.startEntered, "ExecStart entry")
		client.setInspectScript(
			[]error{&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404}},
			nil,
		)

		graph.Tick(state)

		waitGraphifySignal(t, client.captureCancelled, "capture context cancellation")
		select {
		case <-client.startRelease:
			t.Fatal("ExecStart release channel closed before cancellation was observed")
		default:
		}
		select {
		case <-graph.worker.Done():
		case <-time.After(time.Second):
			t.Fatal("cancelled capture worker did not finish")
		}
		if client.startExit != "cancelled" {
			t.Fatalf("ExecStart exit path = %q, want cancelled", client.startExit)
		}
		if countString(client.callSnapshot(), "start") != 1 {
			t.Fatalf("retirement started capture a second time: %v", client.callSnapshot())
		}
		retirementSaves := 0
		for _, savedState := range saved {
			if graphAttempt(savedState) == nil && nestedInt(savedState, "repo", "failures") == 1 {
				retirementSaves++
			}
		}
		if retirementSaves != 1 {
			t.Fatalf("retirement saves = %d, want one: %#v", retirementSaves, saved)
		}
		events := decodeGraphifyLogs(t, logs.String())
		lost := requireGraphifyOutcome(t, events, "exec_lost", 1)
		assertGraphifyEventFields(t, lost, map[string]any{
			"status": float64(404), "repos": []any{"repo"}, "retry_delay": float64(60),
		})
	})

	t.Run("failed_retirement_does_not_cancel", func(t *testing.T) {
		client := &fakeGraphifyClient{
			startEntered:      make(chan struct{}),
			startRelease:      make(chan struct{}),
			honorStartContext: true,
			captureCancelled:  make(chan struct{}),
		}
		defer releaseGraphifyStart(client)
		state := savedAttemptState("abcdef012345")
		var saved []State
		failRetirement := true
		saves := 0
		var logs strings.Builder
		graph := NewGraphify(client, func(state State) error {
			saves++
			saved = append(saved, cloneStateValue(state))
			if graphAttempt(state) == nil && failRetirement {
				failRetirement = false
				return errors.New("private persistence secret")
			}
			return nil
		}, func() int64 { return 100 }, &logs)

		graph.Tick(state)
		waitGraphifySignal(t, client.startEntered, "ExecStart entry")
		beforeRetirement := cloneStateValue(state)
		client.setInspectScript(
			[]error{&DockerAPIError{StatusCode: 404}, &DockerAPIError{StatusCode: 404}},
			nil,
		)

		graph.Tick(state)

		if !reflect.DeepEqual(state, beforeRetirement) || saves != 2 {
			t.Fatalf("failed retirement changed State or save count: saves=%d state=%#v", saves, state)
		}
		select {
		case <-client.captureCancelled:
			t.Fatal("capture was cancelled despite failed retirement persistence")
		case <-time.After(100 * time.Millisecond):
		}
		if !graph.worker.IsAlive() {
			t.Fatal("capture worker stopped after failed retirement persistence")
		}
		events := decodeGraphifyLogs(t, logs.String())
		persistFailure := requireGraphifyOutcome(t, events, "persist_failure", 1)
		assertGraphifyEventFields(t, persistFailure, map[string]any{"not_persisted": true})
		requireGraphifyOutcome(t, events, "exec_lost", 0)

		close(client.startRelease)
		select {
		case <-graph.worker.Done():
		case <-time.After(time.Second):
			t.Fatal("released capture worker did not finish")
		}
		if client.startExit != "released" || graphAttempt(state) == nil {
			t.Fatalf("release path/attempt = %q / %#v, want released and retained", client.startExit, graphAttempt(state))
		}
	})
}

func assertGraphifyCallCounts(t *testing.T, client *fakeGraphifyClient, inspect, container, create, start int) {
	t.Helper()
	calls := client.callSnapshot()
	for _, want := range []struct {
		name  string
		count int
	}{
		{name: "inspect", count: inspect},
		{name: "container", count: container},
		{name: "create", count: create},
		{name: "start", count: start},
	} {
		if got := countString(calls, want.name); got != want.count {
			t.Errorf("%s calls = %d, want %d; all calls=%v", want.name, got, want.count, calls)
		}
	}
}

func decodeGraphifyLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	const allowedKeys = " event level repo branch sha image count status url error_type exit_code output_tail outcome not_persisted reason exec_id retry_delay repos diagnostic_class "
	if strings.Contains(raw, "private endpoint response") || strings.Contains(raw, "private persistence secret") {
		t.Fatalf("raw error text disclosed in Graphify logs: %s", raw)
	}
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("Graphify log is not JSON: %v; line=%q", err, line)
		}
		if event["event"] != "graphify_refresh" {
			t.Fatalf("unexpected Graphify log event: %#v", event)
		}
		for key := range event {
			if !strings.Contains(allowedKeys, " "+key+" ") {
				t.Errorf("Graphify log contains disallowed key %q: %#v", key, event)
			}
		}
		events = append(events, event)
	}
	return events
}

func requireGraphifyOutcome(t *testing.T, events []map[string]any, outcome string, count int) map[string]any {
	t.Helper()
	var matches []map[string]any
	for _, event := range events {
		if event["outcome"] == outcome {
			matches = append(matches, event)
		}
	}
	if len(matches) != count {
		t.Fatalf("outcome %q count = %d, want %d; events=%#v", outcome, len(matches), count, events)
	}
	if count == 0 {
		return nil
	}
	return matches[0]
}

func assertGraphifyEventFields(t *testing.T, event, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if !reflect.DeepEqual(event[key], value) {
			t.Errorf("Graphify log field %q = %#v, want %#v (event=%#v)", key, event[key], value, event)
		}
	}
}

func waitGraphifySignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func releaseGraphifyStart(client *fakeGraphifyClient) {
	select {
	case <-client.startRelease:
	default:
		close(client.startRelease)
	}
}
