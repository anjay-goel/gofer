package server

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anjay-goel/gofer/internal/core"
	"github.com/anjay-goel/gofer/internal/driver/claude"
	"github.com/anjay-goel/gofer/internal/store"
)

func TestWaitReportsUnfinishedTurns(t *testing.T) {
	idle := `[{"sessionId":"%s","status":"idle"}]`
	between := `[{"sessionId":"%s","status":"idle","state":"working"}]`
	needsYou := `[{"sessionId":"%s","status":"idle","state":"blocked"}]`
	endTurn := `{"type":"assistant","message":{"stop_reason":"end_turn"}}`
	old := -2 * turnGrace
	cases := []struct {
		name            string
		agents          string
		hooks           []string
		inputAge        time.Duration
		token           string
		transcript      string
		wantState       core.State
		wantDetail      string
		wantFailed      bool
		wantUnfinished  bool
		wantUnconfirmed bool
	}{
		{name: "finished", agents: idle, hooks: []string{`{"hook_event_name":"Stop"}`}, wantState: core.StateIdle},
		{name: "scheduled wakeup pending", agents: between, hooks: []string{`{"hook_event_name":"Stop","session_crons":[{"id":"a"}]}`}, wantState: core.StateRunning, wantUnfinished: true},
		{name: "background task pending", agents: between, hooks: []string{`{"hook_event_name":"Stop","background_tasks":[{"id":"a"}]}`}, wantState: core.StateRunning, wantUnfinished: true},
		{name: "wakeup fired and nothing is left", agents: between, hooks: []string{`{"hook_event_name":"Stop","session_crons":[{"id":"a"}]}`, `{"hook_event_name":"Stop","session_crons":[]}`}, wantState: core.StateIdle},
		{name: "ended the turn with a question", agents: needsYou, hooks: []string{`{"hook_event_name":"Stop"}`}, wantState: core.StateIdle},
		{name: "logged out", agents: needsYou, hooks: []string{`{"hook_event_name":"StopFailure","error":"authentication_failed"}`}, wantState: core.StateFailed, wantDetail: "authentication_failed", wantFailed: true},
		{name: "api error", agents: idle, hooks: []string{`{"hook_event_name":"StopFailure","error":"rate_limit"}`}, wantState: core.StateFailed, wantDetail: "rate_limit", wantFailed: true},
		{name: "later turn clears the error", agents: idle, hooks: []string{`{"hook_event_name":"StopFailure","error":"rate_limit"}`, `{"hook_event_name":"Stop"}`}, wantState: core.StateIdle},
		{name: "job failed", agents: `[{"id":"aaaaaaaa","sessionId":"%s","state":"failed"}]`, wantState: core.StateFailed, wantFailed: true},
		{name: "killed mid turn", agents: `[]`, wantState: core.StateStopped, wantFailed: true},
		{name: "stopped after a turn whose stop hook was lost", agents: `[]`, inputAge: old, transcript: endTurn, wantState: core.StateStopped},
		{name: "blocked shows the notification", agents: `[{"sessionId":"%s","status":"waiting","waitingFor":"permission prompt"}]`, hooks: []string{`{"hook_event_name":"Notification","message":"Claude needs your permission to use Bash"}`}, wantState: core.StateBlocked, wantDetail: "Claude needs your permission to use Bash", wantUnfinished: true},
		{name: "idle before the turn starts", agents: idle, wantState: core.StateIdle, wantUnfinished: true},
		{name: "lost stop hook after the turn ended", agents: idle, inputAge: old, transcript: endTurn, wantState: core.StateIdle},
		{name: "lost stop hook with no sign of the turn ending", agents: idle, inputAge: old, wantState: core.StateIdle, wantUnconfirmed: true},
		{name: "only an earlier turn ended", agents: idle, inputAge: old, token: "gofer-0123456789", transcript: endTurn, wantState: core.StateIdle, wantUnconfirmed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			inputAge := tc.inputAge
			if inputAge == 0 {
				inputAge = -time.Second
			}
			f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home, LastInput: time.Now().UTC().Add(inputAge), LastToken: tc.token})
			f.write(t, ".claude/projects/p/"+sessionID+".jsonl", tc.transcript)
			for _, hook := range tc.hooks {
				f.srv.Hook("a", strings.NewReader(hook))
			}
			r, err := f.srv.wait(core.WaitParams{Names: []string{"a"}, Timeout: 1})
			must(t, err)
			v := r.Views[0]
			if r.Finished == tc.wantUnfinished || r.Failed != tc.wantFailed || r.Unconfirmed != tc.wantUnconfirmed || v.State != tc.wantState || v.Detail != tc.wantDetail {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestWaitAnyReturnsTheFirstToSettle(t *testing.T) {
	const other = "bbbbbbbb-0000-0000-0000-000000000000"
	rows := func(a, b string) string {
		return fmt.Sprintf(`[{"sessionId":"%s",%s},{"sessionId":"%s",%s}]`, sessionID, a, other, b)
	}
	busy, idle, waiting := `"status":"busy"`, `"status":"idle"`, `"status":"waiting"`
	cases := []struct {
		name        string
		agents      string
		stopped     []string
		wantName    string
		wantBlocked bool
		wantFailed  bool
	}{
		{name: "nothing settled", agents: rows(busy, busy)},
		{name: "idle before its turn doesn't count", agents: rows(idle, busy)},
		{name: "the second settled", agents: rows(busy, idle), stopped: []string{"b"}, wantName: "b"},
		{name: "the first of two settled", agents: rows(idle, idle), stopped: []string{"a", "b"}, wantName: "a"},
		{name: "blocked counts, and exits like blocked", agents: rows(busy, waiting), wantName: "b", wantBlocked: true},
		{name: "a dead agent counts, and exits like failed", agents: fmt.Sprintf(`[{"sessionId":"%s",%s}]`, other, busy), wantName: "a", wantFailed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			now := time.Now().UTC()
			f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home, LastInput: now})
			f.create(t, store.Agent{Name: "b", SessionID: other, Dir: f.home, LastInput: now})
			for _, name := range tc.stopped {
				f.srv.Hook(name, strings.NewReader(`{"hook_event_name":"Stop"}`))
			}
			r, err := f.srv.wait(core.WaitParams{Names: []string{"a", "b"}, Any: true})
			must(t, err)
			if r.Done() != (tc.wantName != "") || r.Blocked != tc.wantBlocked || r.Failed != tc.wantFailed {
				t.Fatalf("result = %+v", r)
			}
			if tc.wantName != "" && (len(r.Views) != 1 || r.Views[0].Name != tc.wantName) {
				t.Fatalf("views = %+v", r.Views)
			}
		})
	}
}

func TestListLeadsWithWhatNeedsYou(t *testing.T) {
	sessions := []string{}
	rows := []string{}
	add := func(row string) string {
		id := fmt.Sprintf("%08d-0000-0000-0000-000000000000", len(sessions))
		sessions = append(sessions, id)
		rows = append(rows, fmt.Sprintf(`{"sessionId":"%s",%s}`, id, row))
		return id
	}
	done, busy := add(`"status":"idle"`), add(`"status":"busy"`)
	news, fail := add(`"status":"idle"`), add(`"status":"idle"`)
	blocked := add(`"status":"waiting"`)
	f := newFixture(t, "["+strings.Join(rows, ",")+"]")
	repo := filepath.Join(f.home, "api")
	base := gitRepo(t, repo)
	gitIn(t, repo, "branch", "agent/news")
	gitIn(t, repo, "checkout", "-q", "agent/news")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "two")
	now := time.Now().UTC()
	for i, a := range []store.Agent{
		{Name: "done", SessionID: done},
		{Name: "busy", SessionID: busy, LastInput: now},
		{Name: "news", SessionID: news, Repo: repo, Branch: "agent/news", Base: base},
		{Name: "fail", SessionID: fail},
		{Name: "blocked", SessionID: blocked},
		{Name: "dead", SessionID: "99999999-0000-0000-0000-000000000000", LastInput: now},
	} {
		a.Dir, a.Created = f.home, now.Add(time.Duration(i)*time.Second)
		f.create(t, a)
	}
	f.srv.Hook("news", strings.NewReader(`{"hook_event_name":"Stop","last_assistant_message":"## Summary\n\nFixed the race\nmore"}`))
	f.srv.Hook("fail", strings.NewReader(`{"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"API Error"}`))
	f.srv.Store.Update("done", func(a *store.Agent) { a.LastStop = now })
	f.write(t, ".claude/projects/p/"+done+".jsonl", `{"type":"assistant","message":{"content":[{"type":"text","text":"From the transcript"}]}}`)
	for _, name := range []string{"done", "fail", "blocked", "busy", "dead"} {
		events, _ := f.srv.Store.Events(name)
		f.srv.Store.MarkSeen(name, "c", len(events))
	}
	want := []string{"blocked", "fail", "dead", "news", "busy", "done"}
	for run := 0; run < 2; run++ {
		views, err := f.srv.list(core.ListParams{ClientID: "c", Peek: true})
		must(t, err)
		var got []string
		byName := map[string]core.View{}
		for _, v := range views {
			got, byName[v.Name] = append(got, v.Name), v
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("order = %v", got)
		}
		n := byName["news"]
		if n.Summary != "Fixed the race" || n.Commits == nil || *n.Commits != 2 || n.Ago != "just now" {
			t.Fatalf("news = %+v", n)
		}
		if byName["done"].Summary != "From the transcript" || byName["done"].Commits != nil {
			t.Fatalf("done = %+v", byName["done"])
		}
		if s := byName["fail"].Summary; s != "" {
			t.Fatalf("failed summary = %q", s)
		}
		if byName["blocked"].Next != "gofer attach blocked" {
			t.Fatalf("blocked = %+v", byName["blocked"])
		}
	}
	f.srv.record(target{agent: store.Agent{Name: "news"}}, store.EventMessage, "gofer-0123456789")
	if a, _ := f.srv.Store.Load("news"); a.Summary != "" {
		t.Fatalf("a new turn kept the old summary: %q", a.Summary)
	}
}

func TestFollowDeliversEachEntryOnce(t *testing.T) {
	f := newFixture(t, `[{"sessionId":"%s","status":"busy"}]`)
	f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home, LastInput: time.Now().UTC()})
	transcript := filepath.Join(f.home, ".claude", "projects", "p", sessionID+".jsonl")
	row := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`+"\n", text)
	}
	must(t, os.WriteFile(transcript, []byte(row("one")+row("two")), 0o644))
	start, err := f.srv.logs(core.LogsParams{Name: "a", Limit: 1})
	must(t, err)
	if len(start.Lines) != 1 || start.Lines[0].Text != "two" {
		t.Fatalf("logs = %+v", start)
	}
	empty, err := f.srv.follow(core.FollowParams{Name: "a", Cursor: start.Cursor, Timeout: 0})
	must(t, err)
	if len(empty.Lines) != 0 || empty.Wait.Done() || empty.Cursor != start.Cursor {
		t.Fatalf("follow = %+v", empty)
	}
	file, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o644)
	must(t, err)
	defer file.Close()
	time.AfterFunc(300*time.Millisecond, func() { file.WriteString(row("three")) })
	next, err := f.srv.follow(core.FollowParams{Name: "a", Cursor: start.Cursor, Timeout: 5})
	must(t, err)
	if len(next.Lines) != 1 || next.Lines[0].Text != "three" || next.Wait.Done() {
		t.Fatalf("follow = %+v", next)
	}
	retry, err := f.srv.follow(core.FollowParams{Name: "a", Cursor: start.Cursor, Timeout: 5})
	must(t, err)
	if len(retry.Lines) != 1 || retry.Cursor != next.Cursor {
		t.Fatalf("retry = %+v", retry)
	}
	file.WriteString(row("last words"))
	f.write(t, "agents.json", `[]`)
	final, err := f.srv.follow(core.FollowParams{Name: "a", Cursor: next.Cursor, Timeout: 5})
	must(t, err)
	if !final.Wait.Done() || !final.Wait.Failed || len(final.Lines) != 1 || final.Lines[0].Text != "last words" {
		t.Fatalf("final = %+v", final)
	}
	if _, err := f.srv.follow(core.FollowParams{Name: "nobody", Timeout: 1}); err == nil {
		t.Fatal("followed an unknown agent")
	}
}

func TestWaitOutlastsAFailedAgentList(t *testing.T) {
	f := newFixture(t, `not json`)
	f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home})
	r, err := f.srv.wait(core.WaitParams{Names: []string{"a"}, Timeout: 1})
	must(t, err)
	if r.Done() || !strings.Contains(r.Trouble, "unexpected claude agents output") {
		t.Fatalf("result = %+v", r)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func gitRepo(t *testing.T, dir string) string {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o755))
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
	return gitIn(t, dir, "rev-parse", "HEAD")
}

func TestRunOutcomes(t *testing.T) {
	startWindow, linkWindow = time.Second, time.Second
	cases := []struct {
		name         string
		agents       string
		bgOut        string
		bgCode       string
		wantErr      string
		wantRecord   bool
		wantWorktree bool
		wantSession  string
	}{
		{name: "claude refused", agents: `[]`, bgCode: "1", wantErr: "exited"},
		{name: "unreadable output with no session", agents: `[]`, bgOut: "something else", bgCode: "0", wantErr: "record is kept", wantRecord: true, wantWorktree: true},
		{name: "never listed", agents: `not json`, bgOut: "backgrounded · cccccccc · x", bgCode: "0", wantErr: "record is kept", wantRecord: true, wantWorktree: true},
		{name: "listed under its job id", agents: `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`, bgOut: "backgrounded · cccccccc · x", bgCode: "0", wantRecord: true, wantWorktree: true, wantSession: sessionID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			f.write(t, "bg.out", tc.bgOut)
			f.write(t, "bg.code", tc.bgCode)
			repo := filepath.Join(f.home, "code", "api")
			head := gitRepo(t, repo)
			f.trust(t, repo)
			gitIn(t, repo, "update-ref", core.HandoffRef("r"), head)
			_, err := f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: "api", Root: "code", Prompt: "p", Base: head})
			checkErr(t, err, tc.wantErr)
			agent, loadErr := f.srv.Store.Load("job")
			if (loadErr == nil) != tc.wantRecord {
				t.Fatalf("record: %v, want %v", loadErr, tc.wantRecord)
			}
			if agent.SessionID != tc.wantSession {
				t.Fatalf("session = %q", agent.SessionID)
			}
			_, statErr := os.Stat(worktreePath(repo, "job"))
			if (statErr == nil) != tc.wantWorktree {
				t.Fatalf("worktree: %v, want %v", statErr, tc.wantWorktree)
			}
			if got := gitIn(t, repo, "branch", "--list", "agent/job"); (got != "") != tc.wantWorktree {
				t.Fatalf("branch = %q, want it only with the worktree", got)
			}
			if got := gitIn(t, repo, "for-each-ref", "refs/gofer"); got != "" {
				t.Fatalf("handoff ref left behind: %s", got)
			}
		})
	}
}

func TestFailedWorktreeAddLeavesNothing(t *testing.T) {
	cases := []struct {
		name string
		hook string
	}{
		{"a hook failed after git created the worktree", "exit 1"},
		{"git was killed with the worktree still locked", `touch "$(git rev-parse --git-dir)/locked"; exit 1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, `[]`)
			repo := filepath.Join(f.home, "api")
			head := gitRepo(t, repo)
			f.trust(t, repo)
			hook := filepath.Join(gitIn(t, repo, "rev-parse", "--absolute-git-dir"), "hooks", "post-checkout")
			must(t, os.MkdirAll(filepath.Dir(hook), 0o755))
			must(t, os.WriteFile(hook, []byte("#!/bin/sh\n"+tc.hook+"\n"), 0o755))
			if _, err := f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: repo, Prompt: "p", Base: head}); err == nil {
				t.Fatal("the run succeeded")
			}
			if f.srv.Store.Exists("job") || pathExists(worktreePath(repo, "job")) || gitIn(t, repo, "branch", "--list", "agent/job") != "" {
				t.Fatal("the failed run left something behind")
			}
		})
	}
}

func TestScratchFolderLivesAndDiesWithItsAgent(t *testing.T) {
	cases := []struct {
		name   string
		bgCode string
		remove bool
	}{
		{name: "removed with the agent", bgCode: "0", remove: true},
		{name: "rolled back when claude refuses", bgCode: "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			startWindow, linkWindow = time.Second, time.Second
			f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`)
			f.write(t, "bg.out", "backgrounded · cccccccc · x")
			f.write(t, "bg.code", tc.bgCode)
			keep := filepath.Join(f.home, "code")
			must(t, os.Mkdir(keep, 0o755))
			f.trust(t, keep)
			resolved, err := filepath.EvalSymlinks(f.home)
			must(t, err)
			dir := filepath.Join(resolved, "smoke")
			_, err = f.srv.run(core.RunParams{RequestID: "r", Name: "smoke", Scratch: true, Root: "~", Prompt: "p"})
			if tc.remove {
				must(t, err)
				if !pathExists(dir) || !f.srv.Driver.Trusted(dir, dir) {
					t.Fatal("the folder wasn't ready for the agent")
				}
				_, err = f.srv.remove(core.RemoveParams{Name: "smoke", Force: true})
				must(t, err)
				if pathExists(filepath.Join(f.home, ".claude", "projects", "p")) {
					t.Fatal("the transcript folder was left behind")
				}
			}
			if pathExists(dir) || f.srv.Driver.Trusted(dir, dir) || !pathExists(keep) || !f.srv.trusted(keep) {
				t.Fatalf("cleanup went wrong: run error %v", err)
			}
		})
	}
	f := newFixture(t, `[]`)
	must(t, os.Mkdir(filepath.Join(f.home, "smoke"), 0o755))
	f.write(t, "smoke/keep", "x")
	if _, err := f.srv.run(core.RunParams{RequestID: "r", Name: "smoke", Scratch: true, Root: "~", Prompt: "p"}); err == nil {
		t.Fatal("the run took over an existing folder")
	}
	if !pathExists(filepath.Join(f.home, "smoke", "keep")) {
		t.Fatal("an existing folder was removed")
	}
}

func TestRefusedBeforeProvisioning(t *testing.T) {
	cases := []struct {
		name      string
		untrusted bool
		branch    string
		agent     string
		folder    bool
		wantErr   string
	}{
		{name: "untrusted repo", untrusted: true, wantErr: "Run claude there"},
		{name: "existing branch", branch: "agent/job", wantErr: "branch agent/job already exists"},
		{name: "existing agent", agent: "job", wantErr: "agent named job"},
		{name: "existing worktree folder", folder: true, wantErr: "pick another --name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, `[]`)
			repo := filepath.Join(f.home, "code", "api")
			head := gitRepo(t, repo)
			if !tc.untrusted {
				f.trust(t, repo)
			}
			if tc.branch != "" {
				gitIn(t, repo, "branch", tc.branch)
			}
			if tc.agent != "" {
				f.create(t, store.Agent{Name: tc.agent, Dir: f.home})
			}
			if tc.folder {
				must(t, os.MkdirAll(worktreePath(repo, "job"), 0o755))
			}
			check := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				if tc.untrusted && !strings.Contains(err.Error(), repo) {
					t.Fatalf("error %q doesn't name %s", err, repo)
				}
			}
			_, err := f.srv.prepare(core.PrepareParams{Name: "job", Repo: repo, Root: "/elsewhere"})
			check(err)
			_, err = f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: repo, Root: "/elsewhere", Prompt: "p", Base: head})
			check(err)
			if strings.Contains(f.calls(t), "--bg") {
				t.Fatalf("claude was started: %s", f.calls(t))
			}
			if tc.branch != "" && gitIn(t, repo, "rev-parse", tc.branch) != head {
				t.Fatal("the existing branch moved")
			}
			if tc.branch == "" && gitIn(t, repo, "branch", "--list", "agent/job") != "" {
				t.Fatal("a branch was created")
			}
			if pathExists(worktreePath(repo, "job")) != tc.folder {
				t.Fatal("the worktree folder changed")
			}
		})
	}
}

func TestTrustsFoldersUnderTheRoot(t *testing.T) {
	f := newFixture(t, `[]`)
	root := filepath.Join(f.home, "code")
	repo := filepath.Join(root, "api")
	gitRepo(t, repo)
	linked := filepath.Join(root, "api-linked")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "other", linked)
	outside := filepath.Join(f.home, "other")
	must(t, os.MkdirAll(outside, 0o755))
	second := filepath.Join(f.home, "personal", "bot")
	gitRepo(t, second)
	cases := []struct {
		dir  string
		want bool
	}{
		{outside, false},
		{second, true},
		{f.home, false},
		{linked, true},
		{repo, true},
	}
	for _, tc := range cases {
		err := f.srv.readyDir(tc.dir, root+",~/personal", false)
		if (err == nil) != tc.want || f.srv.trusted(tc.dir) != tc.want {
			t.Errorf("%s: err = %v", tc.dir, err)
		}
	}
}

func TestTrusted(t *testing.T) {
	f := newFixture(t, `[]`)
	repo := filepath.Join(f.home, "repo")
	gitRepo(t, repo)
	inside := filepath.Join(repo, "sub")
	must(t, os.Mkdir(inside, 0o755))
	plain := filepath.Join(f.home, "plain", "deep")
	must(t, os.MkdirAll(plain, 0o755))
	link := filepath.Join(f.home, "link")
	must(t, os.Symlink(repo, link))
	linked := filepath.Join(f.home, "linked")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "linked", linked)
	cases := []struct {
		name    string
		granted string
		dir     string
		want    bool
	}{
		{"the repo itself", repo, repo, true},
		{"a folder inside the repo", repo, inside, true},
		{"a parent of a repo", f.home, repo, false},
		{"a parent of a plain folder", f.home, plain, true},
		{"through a symlink", repo, link, true},
		{"a linked worktree of the repo", repo, linked, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.trust(t, tc.granted)
			if got := f.srv.trusted(tc.dir); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestRepeatedRunReturnsTheSameAgent(t *testing.T) {
	startWindow, linkWindow = time.Second, time.Millisecond
	f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`)
	f.write(t, "bg.out", "backgrounded · cccccccc · x")
	dir := f.trustedDir(t)
	params := core.RunParams{RequestID: "r", Repo: dir, Prompt: "fix the tests"}
	views := make([]core.View, 3)
	var group sync.WaitGroup
	for i := range views {
		group.Add(1)
		go func() {
			defer group.Done()
			view, err := f.srv.run(params)
			if err != nil {
				t.Error(err)
			}
			views[i] = view
		}()
	}
	group.Wait()
	for _, view := range views {
		if view.Name != "fix-the-tests" || view.ID != sessionID {
			t.Fatalf("views = %+v", views)
		}
	}
	if got := strings.Count(f.calls(t), "--bg"); got != 1 {
		t.Fatalf("claude started %d times", got)
	}
	events, err := f.srv.Store.Events("fix-the-tests")
	must(t, err)
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
}

func TestLargePromptReachesTheAgentThroughAFile(t *testing.T) {
	startWindow, linkWindow = time.Second, time.Millisecond
	f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`)
	f.write(t, "bg.out", "backgrounded · cccccccc · x")
	dir := f.trustedDir(t)
	doc := strings.Repeat("x", argLimit)
	_, err := f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: dir, Prompt: "fix it", Doc: doc})
	must(t, err)
	if len(f.calls(t)) > argLimit {
		t.Fatalf("claude was passed %d bytes", len(f.calls(t)))
	}
	pattern := f.srv.Store.Path("job", "brief-*.md")
	briefs, err := filepath.Glob(pattern)
	must(t, err)
	if len(briefs) != 1 || !strings.Contains(f.calls(t), briefs[0]) {
		t.Fatalf("briefs = %v, calls = %q", briefs, f.calls(t))
	}
	brief, err := os.ReadFile(briefs[0])
	must(t, err)
	if !strings.Contains(string(brief), "fix it") || !strings.Contains(string(brief), doc) {
		t.Fatal("the brief is missing the prompt or the document")
	}
	_, err = f.srv.remove(core.RemoveParams{Name: "job", Force: true})
	must(t, err)
	if left, _ := filepath.Glob(pattern); len(left) != 0 {
		t.Fatalf("briefs left behind: %v", left)
	}
}

func TestUnreadableAgentIsReported(t *testing.T) {
	f := newFixture(t, `[]`)
	f.create(t, store.Agent{Name: "bad", Dir: f.home})
	must(t, os.WriteFile(f.srv.Store.Path("bad", "agent.json"), []byte("{"), 0o600))
	views, err := f.srv.list(core.ListParams{})
	must(t, err)
	if len(views) != 1 || views[0].Name != "bad" || views[0].State != core.StateUnknown || !strings.Contains(views[0].Detail, "agent.json") {
		t.Fatalf("views = %+v", views)
	}
	dir := f.trustedDir(t)
	if _, err := f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: dir, Prompt: "p"}); err == nil || !strings.Contains(err.Error(), "gofer rm bad --force") {
		t.Fatalf("error = %v", err)
	}
	if _, err := f.srv.remove(core.RemoveParams{Name: "bad"}); err == nil || !strings.Contains(err.Error(), "agent.json") {
		t.Fatalf("error = %v", err)
	}
	r, err := f.srv.remove(core.RemoveParams{Name: "bad", Force: true})
	must(t, err)
	if r.Note == "" || f.srv.Store.Exists("bad") {
		t.Fatalf("result = %+v", r)
	}
}

func TestRunReportsALinkThatAppearsLate(t *testing.T) {
	startWindow, linkWindow = 5*time.Second, 5*time.Second
	f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`)
	f.write(t, "bg.out", "backgrounded · cccccccc · x")
	dir := f.trustedDir(t)
	must(t, os.MkdirAll(filepath.Join(f.home, ".claude", "sessions"), 0o755))
	time.AfterFunc(700*time.Millisecond, func() {
		f.write(t, ".claude/sessions/42.json", `{"bridgeSessionId":"session_x"}`)
		f.write(t, "agents.json", fmt.Sprintf(`[{"id":"cccccccc","sessionId":"%s","status":"busy","pid":42}]`, sessionID))
	})
	view, err := f.srv.run(core.RunParams{RequestID: "r", Name: "job", Repo: dir, Prompt: "p"})
	must(t, err)
	if view.Link != "https://claude.ai/code/session_x" {
		t.Fatalf("link = %q", view.Link)
	}
}

func TestStop(t *testing.T) {
	cases := []struct {
		name        string
		agents      string
		wantAlready bool
		wantCall    string
	}{
		{name: "running", agents: `[{"id":"cccccccc","sessionId":"%s","status":"busy"}]`, wantCall: "stop cccccccc"},
		{name: "no longer listed", agents: `[]`, wantAlready: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home})
			r, err := f.srv.stop(core.NameParams{Name: "a"})
			must(t, err)
			if r.AlreadyStopped != tc.wantAlready {
				t.Fatalf("result = %+v", r)
			}
			stopped := strings.Contains(f.calls(t), "stop ")
			if stopped != !tc.wantAlready || !strings.Contains(f.calls(t), tc.wantCall) {
				t.Fatalf("calls = %q", f.calls(t))
			}
			events, err := f.srv.Store.Events("a")
			must(t, err)
			if (len(events) == 1) == tc.wantAlready {
				t.Fatalf("events = %+v", events)
			}
		})
	}
	f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","status":"busy"}]`)
	if _, err := f.srv.stop(core.NameParams{}); err == nil || strings.Contains(f.calls(t), "stop ") {
		t.Fatalf("an empty name matched a session: %v, calls = %q", err, f.calls(t))
	}
}

func TestWaitReturnsWorkSinceTheLastInput(t *testing.T) {
	tag := "[gofer-0123456789]"
	assistant := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`, text)
	}
	tool := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`
	notice := `{"type":"user","message":{"role":"user","content":"the tools reconnected"}}`
	echoed := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"old %s"}]}}`, tag)
	quoted := assistant("noted " + tag)
	want := []core.LogLine{
		{Role: "assistant", Text: "the real reply"},
		{Role: "assistant", Text: "noted " + tag},
		{Role: "assistant", Text: "tools are back"},
	}
	cases := []struct {
		name  string
		input string
	}{
		{"resumed as a user row", fmt.Sprintf(`{"type":"user","message":{"role":"user","content":"look again\n\n%s"}}`, tag)},
		{"queued mid turn", fmt.Sprintf(`{"type":"attachment","attachment":{"type":"queued_command","prompt":"look again\n\n%s"}}`, tag)},
		{"enqueued", fmt.Sprintf(`{"type":"queue-operation","operation":"enqueue","content":"look again\n\n%s"}`, tag)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, `[{"sessionId":"%s","status":"idle"}]`)
			f.create(t, store.Agent{Name: "a", SessionID: sessionID, Dir: f.home})
			f.srv.Hook("a", strings.NewReader(`{"hook_event_name":"Stop"}`))
			rows := []string{assistant("the first turn"), tc.input, assistant("the real reply"), tool, echoed, quoted, notice, assistant("tools are back")}
			f.write(t, ".claude/projects/p/"+sessionID+".jsonl", strings.Join(rows, "\n"))
			r, err := f.srv.wait(core.WaitParams{Names: []string{"a"}, Timeout: 1})
			must(t, err)
			if !reflect.DeepEqual(r.Views[0].Work, want) || r.Views[0].ToolCalls != 1 {
				t.Fatalf("view = %+v", r.Views[0])
			}
		})
	}
}

func TestTrimWork(t *testing.T) {
	big := core.LogLine{Role: "assistant", Text: strings.Repeat("x", workLimit/2)}
	reply := core.LogLine{Role: "assistant", Text: "the reply"}
	final := core.LogLine{Role: "assistant", Text: strings.Repeat("y", workLimit*2)}
	note := func(n int) core.LogLine {
		return core.LogLine{Role: "gofer", Text: fmt.Sprintf("%d earlier replies left out", n)}
	}
	cases := []struct {
		name string
		in   []core.LogLine
		want []core.LogLine
	}{
		{"within the limit", []core.LogLine{big, reply}, []core.LogLine{big, reply}},
		{"oldest go first", []core.LogLine{big, big, big, reply}, []core.LogLine{note(2), big, reply}},
		{"the newest reply always stays", []core.LogLine{big, final}, []core.LogLine{note(1), final}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trimWork(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %d lines, want %d", len(got), len(tc.want))
			}
		})
	}
}

func TestRemove(t *testing.T) {
	cases := []struct {
		name       string
		address    string
		agents     string
		repo       string
		force      bool
		wantErr    string
		wantRecord bool
		wantCall   string
		wantNoCall string
	}{
		{name: "uses the job id for a session id", address: sessionID[:8], agents: `[{"id":"cccccccc","sessionId":"%s","state":"done"}]`, wantCall: "rm cccccccc"},
		{name: "missing repo refuses before touching the session", agents: `[{"id":"cccccccc","sessionId":"%s","state":"done"}]`, repo: "/nonexistent/repo", wantErr: "--force", wantRecord: true, wantNoCall: "rm "},
		{name: "missing repo goes with force", agents: `[]`, repo: "/nonexistent/repo", force: true},
		{name: "force keeps a good record when claude can't answer", agents: `not json`, force: true, wantErr: "unexpected claude agents output", wantRecord: true},
		{name: "a running agent needs force", agents: `[{"id":"cccccccc","sessionId":"%s","status":"busy"}]`, wantErr: "a is running. Stop it with gofer stop a, or use --force", wantRecord: true, wantNoCall: "rm "},
		{name: "a blocked agent needs force", agents: `[{"id":"cccccccc","sessionId":"%s","status":"waiting"}]`, wantErr: "a is blocked", wantRecord: true, wantNoCall: "rm "},
		{name: "an agent about to start its turn needs force", agents: `[{"id":"cccccccc","sessionId":"%s","status":"idle"}]`, wantErr: "a is running", wantRecord: true, wantNoCall: "rm "},
		{name: "force removes a running agent", agents: `[{"id":"cccccccc","sessionId":"%s","status":"busy"}]`, force: true, wantCall: "rm cccccccc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			agent := store.Agent{Name: "a", SessionID: sessionID, Dir: f.home, LastInput: time.Now().UTC()}
			if tc.repo != "" {
				agent.Repo, agent.Branch, agent.Dir = tc.repo, "agent/a", filepath.Join(tc.repo, "wt")
			}
			f.create(t, agent)
			_, err := f.srv.remove(core.RemoveParams{Name: cmp.Or(tc.address, "a"), Force: tc.force})
			checkErr(t, err, tc.wantErr)
			if _, err := f.srv.Store.Load("a"); (err == nil) != tc.wantRecord {
				t.Fatalf("record: %v, want %v", err, tc.wantRecord)
			}
			if !strings.Contains(f.calls(t), tc.wantCall) {
				t.Fatalf("calls = %q, want %q", f.calls(t), tc.wantCall)
			}
			if tc.wantNoCall != "" && strings.Contains(f.calls(t), tc.wantNoCall) {
				t.Fatalf("calls = %q, want no %q", f.calls(t), tc.wantNoCall)
			}
		})
	}
}

func TestRemoveWorktreeGitWouldRefuse(t *testing.T) {
	lock := func(t *testing.T, f fixture, dir string) { gitIn(t, dir, "worktree", "lock", dir) }
	submodule := func(t *testing.T, f fixture, dir string) {
		lib := filepath.Join(f.home, "lib")
		gitRepo(t, lib)
		gitIn(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "lib")
		gitIn(t, dir, "commit", "-q", "-m", "add lib")
	}
	cases := []struct {
		name    string
		setup   func(*testing.T, fixture, string)
		force   bool
		wantErr string
	}{
		{name: "a lock holds, and the session survives", setup: lock, wantErr: "couldn't remove the worktree"},
		{name: "force overrides a lock", setup: lock, force: true},
		{name: "a clean tree with submodules needs no force", setup: submodule},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"done"}]`)
			repo := filepath.Join(f.home, "api")
			base := gitRepo(t, repo)
			agent := store.Agent{Name: "a", SessionID: sessionID, Repo: repo, Branch: "agent/a", Base: base, Dir: worktreePath(repo, "a")}
			f.create(t, agent)
			must(t, addWorktree(agent))
			tc.setup(t, f, agent.Dir)
			head := gitIn(t, agent.Dir, "rev-parse", "HEAD")
			_, err := f.srv.remove(core.RemoveParams{Name: "a", Force: tc.force, FetchedHead: head})
			checkErr(t, err, tc.wantErr)
			failed := tc.wantErr != ""
			if pathExists(agent.Dir) != failed || f.srv.Store.Exists("a") != failed || strings.Contains(f.calls(t), "rm cccccccc") == failed {
				t.Fatalf("calls = %q, worktree or record in the wrong state", f.calls(t))
			}
		})
	}
}

func TestRemoveWaitsForADeliveryInProgress(t *testing.T) {
	f := newFixture(t, `[]`)
	f.create(t, store.Agent{Name: "a", Dir: f.home})
	unlock, err := f.srv.Store.LockDelivery("a")
	must(t, err)
	done := make(chan error)
	go func() {
		_, err := f.srv.remove(core.RemoveParams{Name: "a"})
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("remove didn't wait for the delivery lock")
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	must(t, <-done)
}

func TestExcludeWorktrees(t *testing.T) {
	entry := claude.WorktreesDir + "\n"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", entry},
		{"no final newline", "build", "build\n" + entry},
		{"already there", entry + "build\n", entry + "build\n"},
		{"glued to another pattern", "build" + entry, "build" + entry + entry},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			gitRepo(t, repo)
			exclude := filepath.Join(repo, ".git", "info", "exclude")
			must(t, os.WriteFile(exclude, []byte(tc.in), 0o644))
			must(t, excludeWorktrees(repo))
			data, err := os.ReadFile(exclude)
			must(t, err)
			if string(data) != tc.want {
				t.Fatalf("exclude = %q", data)
			}
		})
	}
}

func TestTooOldGit(t *testing.T) {
	cases := map[string]bool{
		"git version 2.16.6":                 true,
		"git version 2.17.0":                 false,
		"git version 2.39.5 (Apple Git-154)": false,
		"something else":                     false,
	}
	for version, want := range cases {
		if got := tooOldGit(version); got != want {
			t.Errorf("%q: got %v", version, got)
		}
	}
}

func TestRemoveProtectsUnfetchedWork(t *testing.T) {
	f := newFixture(t, `[]`)
	repo := filepath.Join(f.home, "api")
	base := gitRepo(t, repo)
	agent := store.Agent{Name: "a", SessionID: sessionID, Repo: repo, Branch: "agent/a", Base: base, Dir: worktreePath(repo, "a")}
	f.create(t, agent)
	must(t, addWorktree(agent))
	must(t, os.WriteFile(filepath.Join(agent.Dir, "new.txt"), []byte("x"), 0o644))
	if _, err := f.srv.remove(core.RemoveParams{Name: "a"}); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("error = %v", err)
	}
	gitIn(t, agent.Dir, "add", ".")
	gitIn(t, agent.Dir, "commit", "-q", "-m", "work")
	head := gitIn(t, agent.Dir, "rev-parse", "HEAD")
	r, err := f.srv.remove(core.RemoveParams{Name: "a"})
	must(t, err)
	if r.Unfetched != head {
		t.Fatalf("result = %+v, want %s", r, head)
	}
	if _, err := f.srv.Store.Load("a"); err != nil {
		t.Fatalf("the record went with the check: %v", err)
	}
	r, err = f.srv.remove(core.RemoveParams{Name: "a", FetchedHead: head})
	must(t, err)
	if _, err := f.srv.Store.Load("a"); err == nil || r.Note != "kept branch agent/a" {
		t.Fatalf("result = %+v, record: %v", r, err)
	}
}

func TestResolve(t *testing.T) {
	cases := []struct {
		name    string
		session string
		agents  string
		wantJob string
		wantErr string
	}{
		{name: "job id, not the session prefix", session: sessionID, agents: `[{"id":"cccccccc","sessionId":"%s","state":"done"}]`, wantJob: "cccccccc"},
		{name: "no session yet", agents: `[]`, wantErr: "no session yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.agents)
			f.create(t, store.Agent{Name: "a", SessionID: tc.session, Dir: f.home})
			r, err := f.srv.resolve(core.ResolveParams{Name: "a"})
			checkErr(t, err, tc.wantErr)
			if r.Job != tc.wantJob {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestResolveGit(t *testing.T) {
	f := newFixture(t, `[]`)
	repo := filepath.Join(f.home, "api")
	base := gitRepo(t, repo)
	repo, err := filepath.EvalSymlinks(repo)
	must(t, err)
	must(t, os.Mkdir(filepath.Join(repo, "sub"), 0o755))
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "next")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	branch := gitIn(t, repo, "symbolic-ref", "--short", "HEAD")
	plain := t.TempDir()
	cases := []struct {
		name  string
		agent store.Agent
		want  core.ResolveResult
	}{
		{"recorded start, from a subfolder", store.Agent{Dir: filepath.Join(repo, "sub"), Base: base}, core.ResolveResult{Dir: repo, Base: base, Branch: branch}},
		{"no recorded start", store.Agent{Dir: repo}, core.ResolveResult{Dir: repo, Base: head, Branch: branch}},
		{"a start the repo has lost", store.Agent{Dir: repo, Base: strings.Repeat("0", 39) + "1"}, core.ResolveResult{Dir: repo, Base: head, Branch: branch}},
		{"gofer branch", store.Agent{Dir: repo, Base: base, Branch: "agent/a"}, core.ResolveResult{Dir: repo, Base: base, Branch: "agent/a"}},
		{"not a repo", store.Agent{Dir: plain}, core.ResolveResult{Dir: plain, GitError: plain + " isn't a git repo"}},
		{"gone", store.Agent{Dir: "/nonexistent/a"}, core.ResolveResult{Dir: "/nonexistent/a", GitError: "/nonexistent/a is gone"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.agent.Name, tc.agent.SessionID = "a", sessionID
			must(t, f.srv.Store.Delete("a"))
			f.create(t, tc.agent)
			tc.want.Name = "a"
			r, err := f.srv.resolve(core.ResolveParams{Name: "a", Git: true})
			must(t, err)
			r.Note = ""
			if r != tc.want {
				t.Fatalf("result = %+v, want %+v", r, tc.want)
			}
		})
	}
	must(t, os.WriteFile(filepath.Join(repo, "new.txt"), []byte("x"), 0o644))
	r, err := f.srv.resolve(core.ResolveParams{Name: "a", Git: false})
	must(t, err)
	if r.Base != "" || r.Dirty {
		t.Fatalf("plain resolve read git: %+v", r)
	}
	a := store.Agent{Name: "b", SessionID: sessionID[:7] + "x" + sessionID[8:], Dir: repo}
	f.create(t, a)
	if r, err = f.srv.resolve(core.ResolveParams{Name: "b", Git: true}); err != nil || !r.Dirty {
		t.Fatalf("result = %+v, %v", r, err)
	}
	admitted, err := f.srv.admit(core.RunParams{Name: "c", Repo: repo})
	must(t, err)
	if admitted.Base != head || admitted.Branch != "" {
		t.Fatalf("admitted = %+v, want the start at %s", admitted, head)
	}
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestCleanInput(t *testing.T) {
	claudeWrapped := "Another Claude session sent a message:\ngo on\n\n[gofer-0123456789]\n\nThis came from another Claude session, so act on it."
	cases := map[string]string{
		"fix it\n\n" + closing:        "fix it",
		"go on\n\n[gofer-0123456789]": "go on",
		claudeWrapped:                 "go on",
		"plain":                       "plain",
	}
	for input, want := range cases {
		if got := cleanInput(input); got != want {
			t.Errorf("%q: got %q", input, got)
		}
	}
}

func TestUnnamedRunStopsWhenTheWorktreePathIsUnusable(t *testing.T) {
	f := newFixture(t, `[]`)
	repo := filepath.Join(f.home, "api")
	head := gitRepo(t, repo)
	must(t, os.WriteFile(filepath.Join(repo, ".claude"), nil, 0o644))
	f.trust(t, repo)
	_, err := f.srv.run(core.RunParams{RequestID: "r", Repo: repo, Prompt: "job", Base: head})
	if err == nil || !strings.Contains(err.Error(), "can't create a worktree") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunSkipsKeptBranches(t *testing.T) {
	startWindow, linkWindow = time.Second, time.Millisecond
	f := newFixture(t, `[{"id":"cccccccc","sessionId":"%s","state":"working"}]`)
	f.write(t, "bg.out", "backgrounded · cccccccc · x")
	repo := filepath.Join(f.home, "api")
	head := gitRepo(t, repo)
	gitIn(t, repo, "branch", "agent/job")
	f.trust(t, repo)
	view, err := f.srv.run(core.RunParams{RequestID: "r", Repo: repo, Prompt: "job", Base: head})
	must(t, err)
	if view.Name != "job-2" || view.Branch != "agent/job-2" {
		t.Fatalf("view = %+v", view)
	}
}
