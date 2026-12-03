package queue

import (
	"reflect"
	"testing"
)

func TestPlanRecoveryRequeuesOnlyAfterTwoLeaselessPasses(t *testing.T) {
	a := `{"id":"a"}`
	b := `{"id":"b"}`
	entries := []string{a, b}
	leased := map[string]bool{a: false, b: true}

	requeue, suspects := planRecovery(entries, leased, map[string]struct{}{})
	if len(requeue) != 0 {
		t.Fatalf("first pass must not requeue, got %v", requeue)
	}
	if _, ok := suspects[a]; !ok || len(suspects) != 1 {
		t.Fatalf("expected only %s suspected, got %v", a, suspects)
	}

	requeue, suspects = planRecovery(entries, leased, suspects)
	if !reflect.DeepEqual(requeue, []string{a}) {
		t.Fatalf("second pass should requeue %s, got %v", a, requeue)
	}
	if len(suspects) != 0 {
		t.Fatalf("requeued entry should leave suspects, got %v", suspects)
	}
}

func TestPlanRecoveryForgetsSuspectThatRegainedLease(t *testing.T) {
	a := `{"id":"a"}`
	requeue, suspects := planRecovery([]string{a}, map[string]bool{a: true}, map[string]struct{}{a: {}})
	if len(requeue) != 0 || len(suspects) != 0 {
		t.Fatalf("leased job must be left alone, got requeue=%v suspects=%v", requeue, suspects)
	}
}

func TestExceedsAttempts(t *testing.T) {
	if exceedsAttempts(3, 3) {
		t.Fatal("third attempt is allowed")
	}
	if !exceedsAttempts(4, 3) {
		t.Fatal("fourth attempt must be refused")
	}
	if exceedsAttempts(0, 3) {
		t.Fatal("a failed counter read (0) must not refuse the job")
	}
}

func TestReliableKeysShareQueuePrefix(t *testing.T) {
	q := "oxygen-database-queues:transcode"
	if processingKey(q) != q+":processing" || attemptsKey(q) != q+":attempts" || leaseKey(q, "id1") != q+":lease:id1" {
		t.Fatal("key layout changed; Laravel's stale-job reaper reads the lease key")
	}
}

func TestJobIDOf(t *testing.T) {
	if jobIDOf(`{"id":"x","organization_id":"o"}`) != "x" || jobIDOf("not json") != "" {
		t.Fatal("jobIDOf decoded unexpectedly")
	}
}
