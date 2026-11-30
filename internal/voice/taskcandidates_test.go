package voice

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
)

func candidateSeed(t *testing.T, db *sql.DB, now time.Time, seed rosterSeed, title string) {
	t.Helper()
	seedRosterTask(t, db, now, seed)
	rosterExec(t, db, `UPDATE tasks SET goal=?,title='duplicate display title' WHERE id=?`, title, seed.id)
}

func candidateRequests(got []taskCandidate) []string {
	var out []string
	for _, c := range got {
		out = append(out, c.Goal)
	}
	return out
}

func TestUndeliveredAppendIsNotContinuationInput(t *testing.T) {
	db, svc, now := rosterFixture(t)
	candidateSeed(t, db, now, rosterSeed{id: "prior", status: "complete"}, "prior budget task")
	rosterExec(t, db, `INSERT INTO runs(id,task_id,attempt_id,status,fence,authorized_device_id,command_id,goal,profile_id,harness,runtime_route_id,model_route_id,role,started_at) VALUES('run','prior','attempt','stopped',1,'device-owner','cmd-prior','goal','worker','opencode','runtime','model','worker',?)`, now.Add(-time.Hour).Format(time.RFC3339Nano))
	for _, id := range []string{"delivered", "missing", "uncertain"} {
		rosterExec(t, db, `INSERT INTO task_entries(id,task_id,kind,content,author_device_id,created_at) VALUES(?,'prior','user_message',?,'device-owner',?)`, id, id, now.Add(-time.Minute).Format(time.RFC3339Nano))
	}
	rosterExec(t, db, `INSERT INTO run_append_outcomes(run_id,entry_id,status) VALUES('run','missing','not_sent'),('run','uncertain','unconfirmed')`)
	ctx := t.Context()
	candidates, err := svc.taskCandidates(ctx, db, "owner", "prior budget", now, 8)
	if err != nil || len(candidates) != 1 || !reflect.DeepEqual(candidates[0].Additions, []string{"delivered"}) {
		t.Fatalf("candidate additions=%v err=%v", candidates, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	prior, _, err := readPriorTaskContext(ctx, tx, contracts.Principal{SubjectID: "owner"}, "prior", "current")
	if err != nil || !reflect.DeepEqual(prior.Additions, []string{"delivered"}) {
		t.Fatalf("continuation context=%v err=%v", prior, err)
	}
}

func TestCandidatesTermsAndWildcardEscaping(t *testing.T) {
	want := []string{"report", "2026", "研究", "究进", "进展", "中", "abc", "def"}
	if got := candidateTerms("Please the REPORT 2026 研究进展 中 abc%def_ a I"); !reflect.DeepEqual(got, want) {
		t.Fatalf("terms=%q want=%q", got, want)
	}
	if got := candidateTerms(strings.Repeat("report ", 30)); !reflect.DeepEqual(got, []string{"report"}) {
		t.Fatalf("duplicate terms=%q", got)
	}
	var words []string
	for i := 0; i < 30; i++ {
		words = append(words, fmt.Sprintf("word%d", i))
	}
	if got := candidateTerms(strings.Join(words, " ")); !reflect.DeepEqual(got, words) {
		t.Fatalf("all terms=%q want=%q", got, words)
	}
	var cjk []rune
	var bigrams []string
	for r := rune(0x4e00); r < 0x4e20; r++ {
		cjk = append(cjk, r)
		if len(cjk) > 1 {
			bigrams = append(bigrams, string(cjk[len(cjk)-2:]))
		}
	}
	if got := candidateTerms(string(cjk)); !reflect.DeepEqual(got, bigrams) {
		t.Fatalf("all CJK bigrams=%q want=%q", got, bigrams)
	}
	db, svc, now := rosterFixture(t)
	var match bool
	if err := db.QueryRow(`SELECT ? LIKE ? ESCAPE '\'`, "literal%_\\", candidateLikePattern("%_\\")).Scan(&match); err != nil || !match {
		t.Fatalf("literal LIKE match=%v err=%v", match, err)
	}
	if err := db.QueryRow(`SELECT ? LIKE ? ESCAPE '\'`, "anything", candidateLikePattern("%_")).Scan(&match); err != nil || match {
		t.Fatalf("wildcard escaped=%v err=%v", match, err)
	}
	candidateSeed(t, db, now, rosterSeed{id: "match", status: "complete"}, "budget")
	got, err := svc.taskCandidates(context.Background(), db, "owner", "%_", now, 8)
	if err != nil || len(got) != 0 {
		t.Fatalf("punctuation query=%+v err=%v", got, err)
	}
}

func TestCandidatesChineseEnglishAndCrossSession(t *testing.T) {
	db, svc, now := rosterFixture(t)
	candidateSeed(t, db, now, rosterSeed{id: "chinese", status: "complete", session: "other-call"}, "调查项目研究进展")
	candidateSeed(t, db, now, rosterSeed{id: "english", status: "complete", result: "BUDGET report available"}, "other")
	for _, tc := range []struct{ text, want string }{{"项目研究", "调查项目研究进展"}, {"Please report the budget", "other"}} {
		got, err := svc.taskCandidates(context.Background(), db, "owner", tc.text, now, 8)
		if err != nil || len(got) != 1 || got[0].Goal != tc.want {
			t.Fatalf("%q got=%+v err=%v", tc.text, got, err)
		}
	}
}

func TestCandidatesTitleWeightRankingAndOldestPresentation(t *testing.T) {
	db, svc, now := rosterFixture(t)
	candidateSeed(t, db, now, rosterSeed{id: "title", status: "complete", created: now.Add(-4 * time.Hour)}, "budget")
	candidateSeed(t, db, now, rosterSeed{id: "result", status: "complete", result: "budget", created: now.Add(-2 * time.Hour)}, "unrelated")
	got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 1)
	if err != nil || len(got) != 1 || got[0].Goal != "budget" {
		t.Fatalf("title weight got=%+v err=%v", got, err)
	}
	got, err = svc.taskCandidates(context.Background(), db, "owner", "budget", now, 2)
	if err != nil || !reflect.DeepEqual(candidateRequests(got), []string{"budget", "unrelated"}) {
		t.Fatalf("oldest presentation got=%+v err=%v", got, err)
	}
	candidateSeed(t, db, now, rosterSeed{id: "new-title", status: "complete", created: now.Add(-3 * time.Hour)}, "budget latest")
	got, err = svc.taskCandidates(context.Background(), db, "owner", "budget", now, 1)
	if err != nil || len(got) != 1 || got[0].Goal != "budget latest" {
		t.Fatalf("score tie recency got=%+v err=%v", got, err)
	}
}

func TestCandidatesOldestPresentationPreservesNewestSelection(t *testing.T) {
	db, svc, now := rosterFixture(t)
	rosterExec(t, db, `UPDATE voice_sessions SET created_at=? WHERE id='other-call'`, now.Add(-time.Hour).Format(time.RFC3339Nano))
	for _, seed := range []rosterSeed{
		{id: "excluded-old", status: "active", created: now.Add(-3 * time.Minute)},
		{id: "a", status: "active", created: now.Add(-2 * time.Minute)},
		{id: "b", status: "active", created: now.Add(-2 * time.Minute)},
		{id: "new", status: "active", created: now.Add(-time.Minute)},
	} {
		candidateSeed(t, db, now, seed, "budget")
	}
	for _, status := range []string{"active", "complete"} {
		rosterExec(t, db, `UPDATE tasks SET status=?`, status)
		got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 3)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range got {
			ids = append(ids, c.TaskID)
		}
		if !reflect.DeepEqual(ids, []string{"a", "b", "new"}) {
			t.Fatalf("status=%s selected/presented IDs=%v", status, ids)
		}
		got, err = svc.taskCandidates(context.Background(), db, "owner", "budget", now, 2)
		if err != nil || len(got) != 2 || got[0].TaskID != "b" || got[1].TaskID != "new" {
			t.Fatalf("status=%s newest selection/tie break changed: got=%+v err=%v", status, got, err)
		}
	}
}

func TestCandidatesOwnerStatusAndNoAgeLimit(t *testing.T) {
	db, svc, now := rosterFixture(t)
	seeds := []rosterSeed{
		{id: "queued", status: "queued"}, {id: "active", status: "active"},
		{id: "waiting", status: "waiting"}, {id: "awaiting", status: "awaiting_user"},
		{id: "complete", status: "complete", created: now.Add(-30 * 24 * time.Hour)},
		{id: "old", status: "complete", created: now.Add(-365 * 24 * time.Hour)},
		{id: "future", status: "active", created: now.Add(time.Minute)},
		{id: "failed", status: "failed"}, {id: "canceled", status: "canceled"}, {id: "paused", status: "paused"},
		{id: "other-owner", status: "active", owner: "other-owner"},
	}
	for _, seed := range seeds {
		candidateSeed(t, db, now, seed, "budget "+seed.id)
	}
	got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 20)
	if err != nil || len(got) != 7 {
		t.Fatalf("filters got=%+v err=%v", got, err)
	}
	for _, c := range got {
		if strings.Contains(c.Goal, "other") || c.Goal == "budget future" {
			t.Fatalf("unexpected candidate=%+v", c)
		}
	}
	if got[0].Goal != "budget old" {
		t.Fatalf("year-old match missing: %+v", got)
	}
}

func TestCandidatesPausedLatestSessionAndCrossSession(t *testing.T) {
	db, svc, now := rosterFixture(t)
	rosterExec(t, db, `UPDATE voice_sessions SET created_at=? WHERE id='other-call'`, now.Add(-time.Hour).Format(time.RFC3339Nano))
	candidateSeed(t, db, now, rosterSeed{id: "paused-latest", status: "paused", created: now.Add(-time.Minute)}, "unrelated latest task")
	candidateSeed(t, db, now, rosterSeed{id: "paused-older", status: "paused", session: "other-call", created: now.Add(-24 * time.Hour)}, "budget research")
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"", []string{"unrelated latest task"}},
		{"budget", []string{"budget research", "unrelated latest task"}},
	} {
		got, err := svc.taskCandidates(context.Background(), db, "owner", tc.text, now, 8)
		if err != nil || !reflect.DeepEqual(candidateRequests(got), tc.want) {
			t.Fatalf("text=%q paused candidates=%+v err=%v", tc.text, got, err)
		}
		for _, c := range got {
			if c.Status != "paused" || c.Result != "" || len(c.PendingQuestions) != 0 {
				t.Fatalf("paused facts changed: %+v", c)
			}
		}
	}
}

func TestCandidatesAlwaysIncludeLatestSessionEmptyTermsAndDedup(t *testing.T) {
	db, svc, now := rosterFixture(t)
	rosterExec(t, db, `UPDATE voice_sessions SET created_at=? WHERE id='other-call'`, now.Add(-30*time.Minute).Format(time.RFC3339Nano))
	rosterExec(t, db, `UPDATE voice_sessions SET created_at=? WHERE id='call'`, now.Add(-2*time.Hour).Format(time.RFC3339Nano))
	for i := 0; i < 7; i++ {
		candidateSeed(t, db, now, rosterSeed{id: fmt.Sprintf("running-%d", i), status: "active", session: "other-call", created: now.Add(time.Duration(-i-1) * time.Minute)}, fmt.Sprintf("budget %d", i))
	}
	for _, seed := range []rosterSeed{
		{id: "old-session", status: "active", created: now.Add(-time.Minute)},
		{id: "too-old", status: "queued", session: "other-call", created: now.Add(-time.Hour - time.Second)},
		{id: "done", status: "complete", session: "other-call", created: now.Add(-time.Minute)},
		{id: "foreign", status: "active", owner: "other-owner", session: "other-call", created: now.Add(-time.Minute)},
	} {
		candidateSeed(t, db, now, seed, "unrelated "+seed.id)
	}
	for _, text := range []string{"", "the is %_", "budget"} {
		got, err := svc.taskCandidates(context.Background(), db, "owner", text, now, 5)
		if err != nil || !reflect.DeepEqual(candidateRequests(got), []string{"budget 4", "budget 3", "budget 2", "budget 1", "budget 0"}) {
			t.Fatalf("text=%q always=%+v err=%v", text, got, err)
		}
	}
	got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 8)
	if err != nil || len(got) != 7 {
		t.Fatalf("dedup got=%+v err=%v", got, err)
	}
	got, err = svc.taskCandidates(context.Background(), db, "owner", "", now, 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("small limit got=%+v err=%v", got, err)
	}
}

func TestCandidatesLimitsAndUnboundedScan(t *testing.T) {
	db, svc, now := rosterFixture(t)
	for i := 0; i < 501; i++ {
		title := "budget"
		if i == 500 {
			title = "uniqueolder"
		}
		candidateSeed(t, db, now, rosterSeed{id: fmt.Sprintf("task-%03d", i), status: "complete", created: now.Add(-time.Duration(i+120) * time.Minute)}, title)
	}
	for _, tc := range []struct{ limit, want int }{{0, 8}, {-1, 8}, {100, 20}, {3, 3}} {
		got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, tc.limit)
		if err != nil || len(got) != tc.want {
			t.Fatalf("limit=%d count=%d err=%v", tc.limit, len(got), err)
		}
	}
	got, err := svc.taskCandidates(context.Background(), db, "owner", "uniqueolder", now, 8)
	if err != nil || !reflect.DeepEqual(candidateRequests(got), []string{"uniqueolder"}) {
		t.Fatalf("match beyond newest 500 tasks got=%+v err=%v", got, err)
	}
}

func TestCandidatesAllTermsParticipate(t *testing.T) {
	db, svc, now := rosterFixture(t)
	var words []string
	for i := 0; i < 30; i++ {
		word := fmt.Sprintf("word%02d", i)
		words = append(words, word)
		candidateSeed(t, db, now, rosterSeed{id: word, status: "complete"}, word)
	}
	// Check each term beyond the former cap, not just token extraction. The
	// final term breaks score ties and must win even with the output limit of 1.
	for _, word := range words {
		rosterExec(t, db, `UPDATE tasks SET result=? WHERE id=?`, word, word)
		got, err := svc.taskCandidates(context.Background(), db, "owner", strings.Join(words, " "), now, 1)
		if err != nil || !reflect.DeepEqual(candidateRequests(got), []string{word}) {
			t.Fatalf("term %q must participate: got=%+v err=%v", word, got, err)
		}
		rosterExec(t, db, `UPDATE tasks SET result='' WHERE id=?`, word)
	}
	// Unlimited terms must not turn into an oversized SQL expression tree.
	for i := 30; i < 1100; i++ {
		words = append(words, fmt.Sprintf("word%04d", i))
	}
	candidateSeed(t, db, now, rosterSeed{id: "last-term", status: "complete", result: words[len(words)-1]}, "last match")
	got, err := svc.taskCandidates(context.Background(), db, "owner", strings.Join(words[30:], " "), now, 1)
	if err != nil || !reflect.DeepEqual(candidateRequests(got), []string{"last match"}) {
		t.Fatalf("long query final term got=%+v err=%v", got, err)
	}
}

func TestCandidatesFieldsAdditionsAndNullHandling(t *testing.T) {
	db, svc, now := rosterFixture(t)
	finished := now.Add(-time.Hour)
	for _, seed := range []rosterSeed{
		{id: "waiting", status: "waiting", interaction: "awaiting_message", question: "Which budget?", result: strings.Repeat("中", 650)},
		{id: "confirmation", status: "awaiting_user", interaction: "explicit_confirmation", question: "Confirm?"},
		{id: "hidden", status: "active", interaction: "awaiting_message", question: "hidden"},
		{id: "approval", status: "waiting", interaction: "approval_required", question: "hidden"},
		{id: "complete", status: "complete", finished: &finished},
		{id: "null-title", status: "complete"},
	} {
		candidateSeed(t, db, now, seed, "budget "+seed.id)
	}
	for i := 0; i < 6; i++ {
		kind := "user_message"
		if i == 5 {
			kind = "system"
		}
		rosterExec(t, db, `INSERT INTO task_entries(id,task_id,kind,content,author_device_id,created_at) VALUES(?,'waiting',?,?,'device-owner',?)`, fmt.Sprintf("entry-%d", i), kind, fmt.Sprintf("%d", i)+strings.Repeat("文", 350), now.Add(time.Duration(-180+i)*time.Minute).Format(time.RFC3339Nano))
	}
	// Nullability is tested against a real SQLite temporary shadow of tasks;
	// production's result/question columns are currently NOT NULL. Titles do
	// not participate in selection: a null title must not hide a matching goal.
	rosterExec(t, db, `CREATE TEMP TABLE tasks AS SELECT * FROM main.tasks`)
	rosterExec(t, db, `UPDATE tasks SET result=NULL,interaction_question=NULL,finished_at=NULL WHERE id='hidden'`)
	rosterExec(t, db, `UPDATE tasks SET title=NULL WHERE id='null-title'`)
	rosterExec(t, db, `PRAGMA query_only=ON`)
	got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 20)
	if err != nil || len(got) != 6 {
		t.Fatalf("fields got=%+v err=%v", got, err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.TaskID)
	}
	if want := []string{"approval", "complete", "confirmation", "hidden", "null-title", "waiting"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("stable candidate IDs=%v want=%v", ids, want)
	}
	for _, c := range got {
		if _, err := time.Parse(time.RFC3339, c.CreatedAt); err != nil {
			t.Fatal(err)
		}
		if c.Goal == "budget waiting" {
			wantAdditions := make([]string, 0, 4)
			for i := 1; i <= 4; i++ {
				wantAdditions = append(wantAdditions, fmt.Sprintf("%d", i)+strings.Repeat("文", 350))
			}
			if c.TaskID != "waiting" || c.Question != "Which budget?" || c.Result != strings.Repeat("中", 650) || !reflect.DeepEqual(c.Additions, wantAdditions) {
				t.Fatalf("waiting facts=%+v", c)
			}
		} else if c.Goal == "budget confirmation" {
			if c.Question != "Confirm?" {
				t.Fatalf("confirmation facts=%+v", c)
			}
		} else if c.Goal == "budget complete" {
			if c.FinishedAt != finished.Format(time.RFC3339Nano) {
				t.Fatalf("finished facts=%+v", c)
			}
		} else if c.Question != "" || c.FinishedAt != "" {
			t.Fatalf("hidden/null facts=%+v", c)
		}
	}
}

func TestCandidatesKnownSynonymRecallLimit(t *testing.T) {
	db, svc, now := rosterFixture(t)
	candidateSeed(t, db, now, rosterSeed{id: "synonym", status: "complete"}, "医生")
	got, err := svc.taskCandidates(context.Background(), db, "owner", "大夫", now, 8)
	if err != nil || len(got) != 0 {
		t.Fatalf("no shared bigram: synonym is intentionally not found, got=%+v err=%v", got, err)
	}
}

func TestCandidatesEmptyAndQueryError(t *testing.T) {
	db, svc, now := rosterFixture(t)
	got, err := svc.taskCandidates(context.Background(), db, "owner", "budget", now, 8)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty=%+v err=%v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.taskCandidates(ctx, db, "owner", "budget", now, 8); err == nil {
		t.Fatal("expected canceled query error")
	}
}
