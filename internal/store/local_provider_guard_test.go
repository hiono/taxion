package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/hiono/taxion/internal/domain"
)

func TestLocalProviderGuardAcrossStores(t *testing.T) {
	ctx := context.Background()
	first, path := newTestStore(t)
	job := newTestJob(t, "job_local_guard", "synthetic request")
	if _, err := first.CreateLocalDraftJob(ctx, job, "cmd_create_guard"); err != nil {
		t.Fatal(err)
	}
	second, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var wait sync.WaitGroup
	errs := make([]error, 2)
	for i, database := range []*Store{first, second} {
		wait.Add(1)
		go func(i int, database *Store) {
			defer wait.Done()
			errs[i] = database.ClaimLocalProviderRun(ctx, job.ID, job.Revision, []string{"run_a", "run_b"}[i])
		}(i, database)
	}
	wait.Wait()
	winner := "run_a"
	if errs[1] == nil {
		winner = "run_b"
	}
	if !((errs[0] == nil && errors.Is(errs[1], ErrLocalProviderUnresolved)) ||
		(errs[1] == nil && errors.Is(errs[0], ErrLocalProviderUnresolved))) {
		t.Fatalf("concurrent claims = %v", errs)
	}
	if err := second.CompleteLocalProviderRun(ctx, job.ID, "wrong", job.Revision); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("wrong completion = %v", err)
	}
	if err := second.ClaimLocalProviderRun(ctx, job.ID, job.Revision, "retry"); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("unresolved claim = %v", err)
	}
	if _, err := first.db.ExecContext(ctx, `CREATE TRIGGER fail_local_completion
		BEFORE UPDATE OF completed_revision ON local_provider_guard
		WHEN NEW.completed_revision IS NOT NULL BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := first.CompleteLocalProviderRun(ctx, job.ID, winner, job.Revision); err == nil {
		t.Fatal("completion unexpectedly succeeded")
	}
	if err := second.ClaimLocalProviderRun(ctx, job.ID, job.Revision, "retry"); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("failed completion released claim: %v", err)
	}
	if _, err := first.db.ExecContext(ctx, "DROP TRIGGER fail_local_completion"); err != nil {
		t.Fatal(err)
	}
	if err := first.CompleteLocalProviderRun(ctx, job.ID, winner, job.Revision); err != nil {
		t.Fatal(err)
	}
	if err := second.ClaimLocalProviderRun(ctx, job.ID, job.Revision, "next"); err != nil {
		t.Fatalf("claim after completion: %v", err)
	}
}

func TestLocalProviderGuardDoesNotCompleteConcurrentHistory(t *testing.T) {
	ctx := context.Background()
	first, path := newTestStore(t)
	job := newTestJob(t, "job_local_concurrent", "synthetic request")
	if _, err := first.CreateLocalDraftJob(ctx, job, "cmd_create_concurrent"); err != nil {
		t.Fatal(err)
	}
	second, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := first.ClaimLocalProviderRun(ctx, job.ID, job.Revision, "run"); err != nil {
		t.Fatal(err)
	}
	request := domain.JobMessageRequest{
		Sender:    domain.ActorRef{Kind: domain.ActorController, ID: domain.ControllerActorID},
		Recipient: domain.ActorRef{Kind: domain.ActorOrchestrator, ID: domain.OrchestratorActorID},
		Body:      "synthetic result",
	}
	receipt, _, err := first.AddJobMessage(ctx, job.ID, job.Revision, "cmd_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", request)
	if err != nil {
		t.Fatal(err)
	}
	request.Body = "concurrent untracked history"
	if _, _, err := second.AddJobMessage(ctx, job.ID, receipt.Revision, "cmd_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", request); err != nil {
		t.Fatal(err)
	}
	if err := first.CompleteLocalProviderRun(ctx, job.ID, "run", receipt.Revision); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("completion with concurrent history = %v; want unresolved", err)
	}
	current, err := second.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.ClaimLocalProviderRun(ctx, job.ID, current.Revision, "retry"); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("concurrent history accepted for a new run: %v", err)
	}
}

func TestLocalProviderGuardMigratesLegacyWithoutAssumingCompletion(t *testing.T) {
	ctx := context.Background()
	database, path := newTestStore(t)
	job := newTestJob(t, "job_legacy_guard", "synthetic request")
	if _, err := database.CreateLocalDraftJob(ctx, job, "cmd_create_legacy"); err != nil {
		t.Fatal(err)
	}
	_, _, err := database.AddJobMessage(ctx, job.ID, job.Revision, "cmd_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", domain.JobMessageRequest{
		Sender:    domain.ActorRef{Kind: domain.ActorController, ID: domain.ControllerActorID},
		Recipient: domain.ActorRef{Kind: domain.ActorOrchestrator, ID: domain.OrchestratorActorID},
		Body:      "legacy request",
	})
	if err != nil {
		t.Fatal(err)
	}
	original, err := database.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.ExecContext(ctx, "DROP TABLE local_provider_guard"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.ExecContext(ctx, "PRAGMA user_version = 3"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	saved, err := reopened.GetJob(ctx, job.ID)
	if err != nil || len(saved.JobMessages) != 1 || saved.JobMessages[0].Body != original.JobMessages[0].Body {
		t.Fatalf("legacy Job = %#v, error = %v", saved, err)
	}
	if err := reopened.ClaimLocalProviderRun(ctx, saved.ID, saved.Revision, "new"); !errors.Is(err, ErrLocalProviderUnresolved) {
		t.Fatalf("legacy run was accepted: %v", err)
	}
}
