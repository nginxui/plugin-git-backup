// Package backup decides when the nginx configuration is backed up, what of
// it, and what a person is told about it.
package backup

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	sdk "github.com/nginxui/plugin-sdk-go"
	"github.com/nginxui/plugin-sdk-go/protocol"

	"github.com/nginxui/plugin-git-backup/internal/remote"
	"github.com/nginxui/plugin-git-backup/internal/settings"
)

// CronMethod is the method the host calls on the schedule.
const CronMethod = "backup.run"

const (
	cronID      = "backup"
	cronCheckID = "schedule-check"
	// runTimeout bounds one backup, a first download included.
	runTimeout = 10 * time.Minute
	// testTimeout ends a settings test before the host gives up on it, see
	// settings_schema.test in plugin.json.
	testTimeout = 40 * time.Second
)

// Texts of the notifications. They are templates the interface translates
// with the files in locales/, so they stay as they are and carry their values
// in the details.
const (
	titleFailed     = "Git backup failed"
	contentFailed   = "The nginx configuration was not backed up. %{reason}"
	titleRecovered  = "Git backup works again"
	contentCurrent  = "The nginx configuration is backed up to %{repository}."
	titleFirst      = "Git backup is set up"
	titleWithheld   = "Files left out of the Git backup"
	contentWithheld = "These files are not in the repository: %{files}"
)

// Host is the part of the host API the runner uses.
type Host interface {
	Files
	Notify(ctx context.Context, level, title, content string, details any) error
	CronRegister(ctx context.Context, id, schedule, method string) error
	CronUnregister(ctx context.Context, id string) error
}

// Timing holds the waits of the runner, so that tests can shorten them.
type Timing struct {
	// Debounce is how long the configuration must be quiet after a change,
	// and MaxWait how long a backup is put off by changes that keep coming.
	Debounce, MaxWait time.Duration
	// Start is the wait before the backup that follows a start or new
	// settings.
	Start time.Duration
	// Retry are the waits after temporary failures, the last one repeats.
	Retry []time.Duration
}

// DefaultTiming is what the plugin runs with.
var DefaultTiming = Timing{
	Debounce: 10 * time.Second,
	MaxWait:  time.Minute,
	Start:    2 * time.Second,
	Retry:    []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute},
}

// Runner runs one backup at a time.
type Runner struct {
	host      Host
	timing    Timing
	repo      *remote.Repo
	stateFile string

	wake chan struct{}

	mu sync.Mutex
	// settings and settingsErr are the result of the last Configure.
	settings    settings.Settings
	settingsErr error
	raw         map[string]any
	// conn belongs to settings and is used by the running backup only.
	conn *remote.Conn
	// changeDue and runDue are when the next backup is due, because of a
	// change of the configuration or for any other reason. Zero is never.
	changeDue, runDue time.Time
	firstChange       time.Time
	cancelRun         context.CancelFunc
	// tellAgain makes the next failure known even when one is known already:
	// the person changed the settings and waits for the outcome.
	tellAgain bool

	// schedule is the registered one. Only the loop uses it.
	schedule string
}

// New returns a runner that keeps its files in dataDir.
func New(host Host, dataDir string, timing Timing) *Runner {
	return &Runner{
		host:      host,
		timing:    timing,
		repo:      remote.NewRepo(filepath.Join(dataDir, "repository.git")),
		stateFile: filepath.Join(dataDir, "state.json"),
		wake:      make(chan struct{}, 1),
	}
}

// Configure takes over new settings and runs a backup with them. The error is
// for the host log, the runner reports it to the person on its own.
func (r *Runner) Configure(values map[string]any) error {
	parsed, err := settings.Parse(values)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.raw != nil && reflect.DeepEqual(r.raw, values) {
		return err
	}
	r.tellAgain = r.raw != nil
	r.raw = values
	r.settings, r.settingsErr = parsed, err
	r.conn = remote.NewConn(parsed)
	if r.cancelRun != nil {
		r.cancelRun()
	}
	r.runDue = time.Now().Add(r.timing.Start)
	r.poke()
	return err
}

// Changed asks for a backup once the configuration has been quiet for a
// moment, so that a burst of changes becomes one commit.
func (r *Runner) Changed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.settings.OnChange {
		return
	}
	now := time.Now()
	if r.changeDue.IsZero() {
		r.firstChange = now
	}
	r.changeDue = now.Add(r.timing.Debounce)
	if latest := r.firstChange.Add(r.timing.MaxWait); r.changeDue.After(latest) {
		r.changeDue = latest
	}
	r.poke()
}

// Now asks for a backup without a wait.
func (r *Runner) Now() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runDue = time.Now()
	r.poke()
}

func (r *Runner) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run is the loop. It returns when ctx ends.
func (r *Runner) Run(ctx context.Context) {
	for {
		var timer <-chan time.Time
		if due := r.due(); !due.IsZero() {
			timer = time.After(time.Until(due))
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-timer:
			r.runOnce(ctx)
			// The process idles for hours after a few seconds of work.
			debug.FreeOSMemory()
		}
	}
}

func (r *Runner) due() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.changeDue.IsZero() || (!r.runDue.IsZero() && r.runDue.Before(r.changeDue)) {
		return r.runDue
	}
	return r.changeDue
}

// runOnce makes one backup and reports how it went.
func (r *Runner) runOnce(ctx context.Context) {
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	r.mu.Lock()
	r.changeDue, r.runDue, r.firstChange = time.Time{}, time.Time{}, time.Time{}
	r.cancelRun = cancel
	s, settingsErr, conn := r.settings, r.settingsErr, r.conn
	r.mu.Unlock()

	result, withheld, err := remote.Result{}, []string(nil), settingsErr
	if err == nil {
		err = r.applySchedule(runCtx, s)
	}
	if err == nil && s.Configured() {
		result, withheld, err = r.backup(runCtx, s, conn)
	}

	r.mu.Lock()
	r.cancelRun = nil
	replaced := r.conn != conn
	tellAgain := r.tellAgain
	if !replaced {
		r.tellAgain = false
	}
	r.mu.Unlock()
	if ctx.Err() != nil || replaced {
		// Stopped from the outside. New settings start a backup of their own.
		return
	}
	if err != nil {
		r.failed(ctx, err, tellAgain)
		return
	}
	if s.Configured() {
		r.succeeded(ctx, s, result, withheld)
	}
}

func (r *Runner) backup(ctx context.Context, s settings.Settings, conn *remote.Conn) (result remote.Result, withheld []string, err error) {
	defer func() {
		// A library must not take the process down on data of a server.
		if p := recover(); p != nil {
			err = fmt.Errorf("unexpected problem: %s", s.Scrub(fmt.Sprint(p)))
		}
	}()
	c := newCollector(ctx, r.host)
	snapshot, err := c.snapshot()
	if err != nil {
		return result, nil, err
	}
	result, err = r.repo.Backup(ctx, conn, remote.Job{
		Settings: s,
		Snapshot: snapshot,
		Message:  commitMessage,
		Time:     time.Now(),
	})
	return result, c.report(), err
}

// applySchedule keeps the cron entry of the host in line with the settings.
func (r *Runner) applySchedule(ctx context.Context, s settings.Settings) error {
	if s.Schedule == r.schedule {
		return nil
	}
	if s.Schedule == "" {
		if err := r.host.CronUnregister(ctx, cronID); err != nil {
			return err
		}
	} else if err := r.host.CronRegister(ctx, cronID, s.Schedule, CronMethod); err != nil {
		return scheduleError(err)
	}
	r.schedule = s.Schedule
	return nil
}

func scheduleError(err error) error {
	var refused *protocol.Error
	if errors.As(err, &refused) && refused.Code == protocol.CodeInvalidParams {
		return sdk.InvalidConfig(settings.KeySchedule, "The schedule is not valid: "+oneLine(refused.Message))
	}
	return err
}

func (r *Runner) failed(ctx context.Context, err error, tellAgain bool) {
	message, temporary := describe(err)
	st := loadState(r.stateFile)
	st.Failures++
	fields := map[string]any{"failures": st.Failures}

	if temporary {
		wait := r.timing.Retry[min(st.Failures, len(r.timing.Retry))-1]
		fields["retry_in"] = wait.String()
		r.mu.Lock()
		if r.runDue.IsZero() {
			r.runDue = time.Now().Add(wait)
		}
		r.mu.Unlock()
	}
	sdk.Logger.Log(sdk.LevelWarn, "backup failed: "+message, fields)

	// One short outage is not worth a notification: a temporary failure is
	// reported when the first retry failed too.
	known := st.Notified && !tellAgain
	if !known && (!temporary || st.Failures > 1 || tellAgain) {
		st.Notified = r.notify(ctx, "error", titleFailed, contentFailed, map[string]any{"reason": message}) || st.Notified
	}
	r.saveState(st)
}

func (r *Runner) succeeded(ctx context.Context, s settings.Settings, result remote.Result, withheld []string) {
	if result.Commit != "" {
		sdk.Logger.Log(sdk.LevelInfo, "backed up", map[string]any{"commit": result.Commit, "files": len(result.Changes)})
	} else {
		sdk.Logger.Log(sdk.LevelDebug, "nothing to back up", nil)
	}

	before := loadState(r.stateFile)
	st := before
	st.Failures = 0
	st.LastSuccess = time.Now().UTC()
	if result.Commit != "" {
		st.LastCommit = result.Commit
	}
	details := map[string]any{"repository": s.URL}
	switch {
	case before.Notified:
		// Without the notice the failure would seem to go on, so it is tried
		// again after the next backup.
		st.Notified = !r.notify(ctx, "success", titleRecovered, contentCurrent, details)
		st.Target = s.Target()
	case before.Target != s.Target():
		if r.notify(ctx, "success", titleFirst, contentCurrent, details) {
			st.Target = s.Target()
		}
	}
	if !slices.Equal(before.Withheld, withheld) {
		if len(withheld) == 0 || r.notify(ctx, "warning", titleWithheld, contentWithheld, map[string]any{"files": listing(withheld)}) {
			st.Withheld = withheld
		}
	}
	r.saveState(st)
}

// listing joins names for a notification, which has room for a few.
func listing(names []string) string {
	const most = 10
	if len(names) > most {
		return strings.Join(names[:most], ", ") + fmt.Sprintf(" +%d", len(names)-most)
	}
	return strings.Join(names, ", ")
}

func (r *Runner) saveState(st state) {
	if err := st.save(r.stateFile); err != nil {
		sdk.Logger.Warnf("save the state: %v", err)
	}
}

func (r *Runner) notify(ctx context.Context, level, title, content string, details map[string]any) bool {
	if err := r.host.Notify(ctx, level, title, content, details); err != nil {
		sdk.Logger.Warnf("raise the notification %q: %v", title, err)
		return false
	}
	return true
}

// describe returns the text of an error for a person and whether a retry can
// help. Errors of the host and the disk are temporary.
func describe(err error) (message string, temporary bool) {
	var failure *remote.Failure
	if errors.As(err, &failure) {
		return failure.Message, failure.Temporary
	}
	var invalid *protocol.Error
	if errors.As(err, &invalid) && invalid.Code == protocol.CodeInvalidConfig {
		return invalid.Message, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "The backup took too long.", true
	}
	return oneLine(err.Error()), true
}

// TestResult answers plugin.settings.test.
type TestResult struct {
	OK bool `json:"ok"`
	// Message is shown to the person as it is.
	Message string `json:"message,omitempty"`
}

// Test checks settings a person has not saved yet. It connects with write
// access but changes nothing.
func (r *Runner) Test(ctx context.Context, values map[string]any) (TestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	s, err := settings.Parse(values)
	if err != nil {
		return TestResult{}, err
	}
	if !s.Configured() {
		return TestResult{}, sdk.InvalidConfig(settings.KeyURL, "Enter the repository URL.")
	}
	if s.Schedule != "" {
		// Only the host can parse a cron expression.
		if err := r.host.CronRegister(ctx, cronCheckID, s.Schedule, CronMethod); err != nil {
			return TestResult{}, scheduleError(err)
		}
		if err := r.host.CronUnregister(ctx, cronCheckID); err != nil {
			return TestResult{}, err
		}
	}
	message, err := remote.Check(ctx, remote.NewConn(s))
	var failure *remote.Failure
	switch {
	case errors.As(err, &failure) && failure.Field != "":
		return TestResult{}, sdk.InvalidConfig(failure.Field, failure.Message)
	case err != nil:
		text, _ := describe(err)
		return TestResult{Message: text}, nil
	}
	return TestResult{OK: true, Message: message}, nil
}
