package controllers

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// fixedClock returns a controllable now function for deterministic sticky-expiry assertions.
func fixedClock(t *time.Time) func() time.Time {
	return func() time.Time { return *t }
}

const (
	testUID     = types.UID("uid-1")
	testTokenRV = "token-rv-1"
	testEtag    = "etag-1"
)

var testKey = types.NamespacedName{Namespace: "ns", Name: "dopplersecret"}

// testManagedSecret is the managed Secret as the operator last wrote it.
func testManagedSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: "secret-uid-1", ResourceVersion: "10"}}
}

// testIdentity is the identity of the test DopplerSecret at a token Secret resourceVersion
// and generation.
func testIdentity(tokenSecretRV string, generation int64) pollIdentity {
	return pollIdentity{key: testKey, uid: testUID, generation: generation, tokenSecretRV: tokenSecretRV}
}

// newTestPollStates builds a pollStates with a deterministic clock and zero jitter so
// sticky expiry is exactly now+stickyBaseDuration and a hold streak's limit now+maxHold.
func newTestPollStates(now *time.Time) *pollStates {
	ps := newPollStates()
	ps.nowFn = fixedClock(now)
	ps.jitterFn = func() time.Duration { return 0 }
	ps.holdJitterFn = func() time.Duration { return 0 }
	return ps
}

func TestPollStateFirstReconcileNoState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	if _, ok := ps.get(testKey); ok {
		t.Fatalf("expected no state for a DopplerSecret never seen")
	}
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); ok {
		t.Fatalf("expected shouldPoll=false when no state exists")
	}
}

func TestPollStateRecordSuccessEnablesPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	st, ok := ps.get(testKey)
	if !ok {
		t.Fatalf("expected state to exist after recordSuccess")
	}
	if st.etag != testEtag || st.tokenSecretRV != testTokenRV || st.generation != 1 {
		t.Fatalf("unexpected state: %+v", st)
	}
	if st.failures != 0 {
		t.Fatalf("expected failures=0, got %d", st.failures)
	}

	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); !ok {
		t.Fatalf("expected shouldPoll=true after a clean success")
	}
}

func TestPollStateChangedUpdatesEtagResetsFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	ps.recordFailure(testIdentity(testTokenRV, 1))
	// "changed" branch re-records success with a fresh etag.
	ps.recordSuccess(testIdentity(testTokenRV, 1), "etag-2", testManagedSecret())

	st, _ := ps.get(testKey)
	if st.etag != "etag-2" {
		t.Fatalf("expected etag updated to etag-2, got %q", st.etag)
	}
	if st.failures != 0 {
		t.Fatalf("expected failures reset to 0, got %d", st.failures)
	}
}

func TestPollStateFailuresAccumulateAndGoStickyAtThree(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 1 failure")
	}
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 2 failures")
	}
	sticky := ps.recordFailure(testIdentity(testTokenRV, 1))
	if !sticky {
		t.Fatalf("expected sticky after 3 failures")
	}

	st, _ := ps.get(testKey)
	if st.failures != 3 {
		t.Fatalf("expected failures=3, got %d", st.failures)
	}
	wantExpiry := now.Add(stickyBaseDuration)
	if !st.stickyUntil.Equal(wantExpiry) {
		t.Fatalf("expected stickyUntil=%v, got %v", wantExpiry, st.stickyUntil)
	}
	// While sticky, polling must be suppressed.
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); ok {
		t.Fatalf("expected shouldPoll=false while sticky")
	}
}

func TestPollStateStickyExpiryResumesPolling(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))

	// Just before expiry: still sticky.
	now = now.Add(stickyBaseDuration - time.Second)
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); ok {
		t.Fatalf("expected still sticky just before expiry")
	}

	// After expiry: polling resumes (etag is still present, identity+gen still match).
	now = now.Add(2 * time.Second)
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); !ok {
		t.Fatalf("expected polling to resume after sticky expiry")
	}
}

func TestPollStateIdentityChangeBypassesPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	if _, ok := ps.shouldPoll(testIdentity("token-rv-2", 1)); ok {
		t.Fatalf("expected shouldPoll=false when the token Secret resourceVersion changes")
	}
}

func TestPollStateGenerationChangeBypassesPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 2)); ok {
		t.Fatalf("expected shouldPoll=false when generation changes")
	}
}

func TestPollStateEmptyEtagBypassesPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), "", testManagedSecret())

	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); ok {
		t.Fatalf("expected shouldPoll=false when etag is empty")
	}
}

func TestPollStateUIDRecreateGetsFreshState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	// A recreate keeps the namespace and name and gets a new UID. The old object's state
	// must not carry over, and must not stay behind either.
	recreated := testIdentity(testTokenRV, 1)
	recreated.uid = types.UID("uid-2")
	if _, ok := ps.shouldPoll(recreated); ok {
		t.Fatalf("expected shouldPoll=false for a recreated DopplerSecret")
	}
	if !ps.shouldAttemptAdoption(recreated) {
		t.Fatalf("expected a recreated DopplerSecret to take the adoption path")
	}
	if _, ok := ps.get(testKey); ok {
		t.Fatalf("expected the old object's state to be dropped")
	}
}

// A failure recorded for a recreated object must start from a clean slate, not add to the
// old object's count.
func TestPollStateUIDRecreateResetsFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))

	recreated := testIdentity(testTokenRV, 1)
	recreated.uid = types.UID("uid-2")
	if sticky := ps.recordFailure(recreated); sticky {
		t.Fatalf("did not expect the old object's failures to count against the recreated one")
	}
	st, _ := ps.get(testKey)
	if st.uid != recreated.uid || st.failures != 1 {
		t.Fatalf("expected state rebound to the recreated object with failures=1, got %+v", st)
	}
}

func TestPollStateEvict(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	ps.evict(testKey)

	if _, ok := ps.get(testKey); ok {
		t.Fatalf("expected state removed after evict")
	}
}

func TestPollStateEvictNilReceiverIsNoOp(t *testing.T) {
	var ps *pollStates
	// Must not panic on a nil receiver so Reconcile callers need not nil-check.
	ps.evict(testKey)
}

func TestPollStateUnsupportedGoesStickyImmediately(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordUnsupported(testIdentity(testTokenRV, 1))

	st, ok := ps.get(testKey)
	if !ok {
		t.Fatalf("expected state to exist after recordUnsupported")
	}
	wantExpiry := now.Add(stickyBaseDuration)
	if !st.stickyUntil.Equal(wantExpiry) {
		t.Fatalf("expected immediate sticky until %v, got %v", wantExpiry, st.stickyUntil)
	}
	// Even with matching identity/gen, a sticky state must not poll.
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); ok {
		t.Fatalf("expected shouldPoll=false when sticky after 501")
	}
}

// TestPollStateUnsupportedSelfHealsAfterStickyExpiry is Finding 3: a 501 (the server's
// signal to stop using v4) must NOT be a permanent condition, since the server can allow v4
// again later. Sticky here behaves exactly like any other failure mode: once the sticky
// window expires, adoption is re-probed. A repeat 501 re-enters sticky; a success resumes
// the v4 path.
func TestPollStateUnsupportedSelfHealsAfterStickyExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	// 501 -> sticky.
	ps.recordUnsupported(testIdentity(testTokenRV, 1))
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible immediately after 501")
	}

	// Just before expiry: still sticky.
	now = now.Add(stickyBaseDuration - time.Second)
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible just before sticky expiry")
	}

	// Expiry: adoption re-probe runs.
	now = now.Add(2 * time.Second)
	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption eligible again after sticky expiry (self-heal re-probe)")
	}

	// Another 501 re-enters sticky, exactly as before.
	ps.recordUnsupported(testIdentity(testTokenRV, 1))
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible again immediately after a second 501")
	}

	// Expire again, then a clean success on the re-probe resumes the v4 path.
	now = now.Add(stickyBaseDuration + time.Second)
	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption eligible after second sticky expiry")
	}
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); !ok {
		t.Fatalf("expected v4 poll path to resume after a success on the re-probe")
	}
}

func TestPollStateJitterWithinBounds(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newPollStates() // real jitterFn
	ps.nowFn = fixedClock(&now)

	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))

	st, _ := ps.get(testKey)
	minExpiry := now.Add(stickyBaseDuration - stickyJitter)
	maxExpiry := now.Add(stickyBaseDuration + stickyJitter)
	if st.stickyUntil.Before(minExpiry) || st.stickyUntil.After(maxExpiry) {
		t.Fatalf("stickyUntil %v out of jitter bounds [%v, %v]", st.stickyUntil, minExpiry, maxExpiry)
	}
}

// --- Finding 2: adoption-eligibility ladder (unify first-adoption retry with sticky) ---

func TestPollStateAdoptionEligibleWhenNoState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption eligible when no state exists")
	}
}

func TestPollStateAdoptionRetriedAfterSingleFailure(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	// First adoption attempt fails: creates state with failures=1, etag="".
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 1 adoption failure")
	}
	st, _ := ps.get(testKey)
	if st.failures != 1 || st.etag != "" {
		t.Fatalf("expected failures=1 etag=\"\" after first adoption failure, got %+v", st)
	}
	// The very next reconcile cycle must retry adoption, not give up.
	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption to be retried on the next cycle after a single failure")
	}
}

func TestPollStateAdoptionBlockedWhileStickyAfterThreeFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); !sticky {
		t.Fatalf("expected sticky after 3 adoption failures")
	}
	// Sticky engaged: adoption must not be attempted while inside the sticky window.
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible while sticky")
	}
}

func TestPollStateAdoptionEligibleAgainAfterStickyExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))
	ps.recordFailure(testIdentity(testTokenRV, 1))

	// Just before expiry: still sticky, no adoption.
	now = now.Add(stickyBaseDuration - time.Second)
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible just before sticky expiry")
	}
	// After expiry: adoption is re-probed.
	now = now.Add(2 * time.Second)
	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption eligible again after sticky expiry")
	}
}

func TestPollStateAdoptionNotEligibleAfterSuccess(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	// A success clears failures and stores an etag; ongoing change detection now flows
	// through shouldPoll, so adoption must no longer be attempted.
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	if ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption NOT eligible after a successful adoption (etag present)")
	}
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); !ok {
		t.Fatalf("expected shouldPoll=true after a clean success")
	}
}

// TestPollStateAdoptionEligibleWhenUnsupportedAfterStickyExpiry is Finding 3: a 501
// must not permanently exclude a resource from adoption. This supersedes the old
// "NotEligibleWhenUnsupported" expectation from the now-removed permanent v4Supported flag:
// an operator released before the server-side v4 flag is turned on must self-heal once the
// flag flips on, which requires the adoption re-probe to run again after sticky expiry.
func TestPollStateAdoptionEligibleWhenUnsupportedAfterStickyExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordUnsupported(testIdentity(testTokenRV, 1))

	now = now.Add(stickyBaseDuration + time.Second)
	if !ps.shouldAttemptAdoption(testIdentity(testTokenRV, 1)) {
		t.Fatalf("expected adoption eligible again after sticky expiry, even after a 501 (self-heal re-probe)")
	}
}

// --- Finding 1: the token Secret's ResourceVersion is part of the poll identity ---

// TestPollStateTokenRotationBypassesPoll proves the effect of Finding 1: an in-place
// credential rotation (same Secret name/namespace, new value) moves the token Secret's
// ResourceVersion, which shouldPoll treats as an identity mismatch and rejects, forcing a
// fresh fetch rather than trusting the stale etag.
func TestPollStateTokenRotationBypassesPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity("rv-1", 1), testEtag, testManagedSecret())

	if _, ok := ps.shouldPoll(testIdentity("rv-1", 1)); !ok {
		t.Fatalf("expected shouldPoll=true before credential rotation")
	}
	if _, ok := ps.shouldPoll(testIdentity("rv-2", 1)); ok {
		t.Fatalf("expected shouldPoll=false after token-secret ResourceVersion change")
	}
	if !ps.shouldAttemptAdoption(testIdentity("rv-2", 1)) {
		t.Fatalf("expected a rotated token to take the adoption path")
	}
}

// --- Finding 1: identity/generation mismatch resets stale state before counting, so
// sticky can actually engage again after a rotation ---

// TestPollStateRecordFailureAfterIdentityChangeEngagesStickyAfterThreeFailures proves the
// bug: without resetting stale state first, a stored identity/generation mismatch made
// recordFailure operate on state that would never itself flip to sticky the way a freshly
// adopted resource's failures would, because subsequent calls kept comparing against the
// OLD identity/generation forever (the entry was never updated to the new identity), so
// callers relying on identity-matched accrual never got a consistent count for the new
// identity. This test proves the fix: 3 consecutive failures against a NEW identity, after
// a prior success under an OLD identity, engages sticky and rebinds the entry to the new
// identity/generation.
func TestPollStateRecordFailureAfterIdentityChangeEngagesStickyAfterThreeFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	// Prior success under the OLD identity (e.g. before a credential rotation).
	ps.recordSuccess(testIdentity("token-rv-old", 1), testEtag, testManagedSecret())

	newIdentity := "token-rv-new"
	sticky := ps.recordFailure(testIdentity(newIdentity, 2))
	if sticky {
		t.Fatalf("did not expect sticky after 1 failure under the new identity")
	}
	st, _ := ps.get(testKey)
	if st.tokenSecretRV != newIdentity || st.generation != 2 {
		t.Fatalf("expected state rebound to the new identity/generation immediately, got %+v", st)
	}
	if st.failures != 1 {
		t.Fatalf("expected failures=1 after the reset+first failure, got %d", st.failures)
	}
	if st.etag != "" {
		t.Fatalf("expected etag cleared on identity reset, got %q", st.etag)
	}

	sticky = ps.recordFailure(testIdentity(newIdentity, 2))
	if sticky {
		t.Fatalf("did not expect sticky after 2 consecutive failures under the new identity")
	}
	sticky = ps.recordFailure(testIdentity(newIdentity, 2))
	if !sticky {
		t.Fatalf("expected sticky after 3 consecutive failures under the new identity")
	}

	st, _ = ps.get(testKey)
	if st.failures != 3 {
		t.Fatalf("expected failures=3, got %d", st.failures)
	}
	if _, ok := ps.shouldPoll(testIdentity(newIdentity, 2)); ok {
		t.Fatalf("expected shouldPoll=false once sticky")
	}
}

// TestPollStateRecordUnsupportedAfterIdentityChangeRebindsState proves the same reset
// applies on the recordUnsupported (501) path.
func TestPollStateRecordUnsupportedAfterIdentityChangeRebindsState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)

	ps.recordSuccess(testIdentity("token-rv-old", 1), testEtag, testManagedSecret())

	newIdentity := "token-rv-new"
	ps.recordUnsupported(testIdentity(newIdentity, 2))

	st, _ := ps.get(testKey)
	if st.tokenSecretRV != newIdentity || st.generation != 2 {
		t.Fatalf("expected state rebound to the new identity/generation, got %+v", st)
	}
	if st.etag != "" {
		t.Fatalf("expected etag cleared on identity reset, got %q", st.etag)
	}
	if ps.nowFn().Before(st.stickyUntil) == false {
		t.Fatalf("expected sticky to be engaged immediately after recordUnsupported")
	}
}

// --- Finding 2: PollCurrent clears the consecutive-failure count ---

func TestPollStateRecordPollCurrentClearsFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())

	// 2 failures, then a "current" poll, then 2 more failures must NOT be sticky: the 3rd
	// consecutive failure is required, and the intervening "current" reset the streak.
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 1 failure")
	}
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 2 failures")
	}

	ps.recordPollCurrent(testIdentity(testTokenRV, 1))
	st, _ := ps.get(testKey)
	if st.failures != 0 {
		t.Fatalf("expected failures reset to 0 after PollCurrent, got %d", st.failures)
	}
	// etag/identity/generation must be preserved (PollCurrent is not a resync).
	if st.etag != testEtag || st.tokenSecretRV != testTokenRV || st.generation != 1 {
		t.Fatalf("expected etag/identity/generation preserved by recordPollCurrent, got %+v", st)
	}

	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("did not expect sticky after 1 failure post-reset")
	}
	if sticky := ps.recordFailure(testIdentity(testTokenRV, 1)); sticky {
		t.Fatalf("expected NOT sticky: only 2 consecutive failures since the last PollCurrent, needs a 3rd")
	}

	st, _ = ps.get(testKey)
	if st.failures != 2 {
		t.Fatalf("expected failures=2, got %d", st.failures)
	}
	if _, ok := ps.shouldPoll(testIdentity(testTokenRV, 1)); !ok {
		t.Fatalf("expected shouldPoll=true: not yet sticky")
	}
}

func TestPollStateRecordPollCurrentNoOpWhenNoState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	// Must not panic when called for a DopplerSecret with no state.
	ps.recordPollCurrent(testIdentity(testTokenRV, 1))
	if _, ok := ps.get(testKey); ok {
		t.Fatalf("expected no state to be created by recordPollCurrent on a missing entry")
	}
}

// --- The managed Secret as last written or verified ---

func TestPollStateManagedSecretVerifiedOnlyForTheRecordedObjectAndVersion(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)

	if ps.managedSecretVerified(id, testManagedSecret()) {
		t.Fatalf("expected no managed Secret to be verified before anything is recorded")
	}

	ps.recordSuccess(id, testEtag, testManagedSecret())

	if !ps.managedSecretVerified(id, testManagedSecret()) {
		t.Fatalf("expected the recorded managed Secret to be verified")
	}
	if ps.managedSecretVerified(id, nil) {
		t.Fatalf("expected a missing managed Secret not to be verified")
	}
	edited := testManagedSecret()
	edited.ResourceVersion = "11"
	if ps.managedSecretVerified(id, edited) {
		t.Fatalf("expected a managed Secret at another resourceVersion not to be verified")
	}
	recreated := testManagedSecret()
	recreated.UID = "secret-uid-2"
	if ps.managedSecretVerified(id, recreated) {
		t.Fatalf("expected a recreated managed Secret not to be verified")
	}
	if ps.managedSecretVerified(testIdentity(testTokenRV, 2), testManagedSecret()) {
		t.Fatalf("expected no managed Secret to be verified for another generation")
	}
}

// A poll etag is only trusted for a managed Secret that a v4 download wrote or verified. A v3
// download that leaves that Secret as it is keeps the etag. One that writes the Secret, or
// finds it changed, drops the etag, so the next cycle downloads through v4. The failure count
// keeps counting v4 failures either way.
func TestPollStateRecordV3DownloadDropsTheEtagForAnotherRevision(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())
	ps.recordFailure(id)

	ps.recordV3Download(id, "v3-etag-1", testManagedSecret())

	st, _ := ps.get(testKey)
	if st.etag != testEtag || st.failures != 1 {
		t.Fatalf("expected etag and failures kept for the revision v4 verified, got %+v", st)
	}

	written := testManagedSecret()
	written.ResourceVersion = "11"
	ps.recordV3Download(id, "v3-etag-2", written)

	st, _ = ps.get(testKey)
	if st.etag != "" {
		t.Fatalf("expected the poll etag dropped for a revision v3 wrote, got %q", st.etag)
	}
	if st.failures != 1 {
		t.Fatalf("expected failures kept, got %d", st.failures)
	}
	if !ps.managedSecretVerified(id, written) {
		t.Fatalf("expected the Secret the v3 download wrote to be verified")
	}
	if ps.managedSecretVerified(id, testManagedSecret()) {
		t.Fatalf("expected the earlier resourceVersion to stop being verified")
	}
	if _, ok := ps.shouldPoll(id); ok {
		t.Fatalf("expected no poll after a v3 write")
	}
	if !ps.shouldAttemptAdoption(id) {
		t.Fatalf("expected the cycle after a v3 write to download through v4")
	}
}

// A managed Secret counts as changed only against a record of it. With nothing on record, as
// after a restart, there is no telling, and the caller keeps trusting the version annotation.
func TestPollStateManagedSecretChangedNeedsARecord(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)

	if ps.managedSecretChanged(id, testManagedSecret()) {
		t.Fatalf("expected no change reported with no state at all")
	}
	ps.recordFailure(id)
	if ps.managedSecretChanged(id, testManagedSecret()) {
		t.Fatalf("expected no change reported while no managed Secret is on record")
	}

	ps.recordV3Download(id, "v3-etag-1", testManagedSecret())

	if ps.managedSecretChanged(id, testManagedSecret()) {
		t.Fatalf("expected the Secret on record not to count as changed")
	}
	edited := testManagedSecret()
	edited.ResourceVersion = "11"
	if !ps.managedSecretChanged(id, edited) {
		t.Fatalf("expected an edited managed Secret to count as changed")
	}
	if !ps.managedSecretChanged(id, nil) {
		t.Fatalf("expected a deleted managed Secret to count as changed")
	}
	if ps.managedSecretChanged(testIdentity(testTokenRV, 2), edited) {
		t.Fatalf("expected no change reported for another generation, which has nothing on record")
	}
}

// The remembered v3 ETag describes the managed Secret as a v3 download left it. It must only
// be offered as If-None-Match while the Secret is still that object at that resourceVersion.
func TestPollStateV3ETagOnlyForTheSecretItDescribes(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)

	if etag := ps.v3ETag(id, testManagedSecret()); etag != "" {
		t.Fatalf("expected no v3 ETag before a v3 download, got %q", etag)
	}

	ps.recordV3Download(id, "v3-etag-1", testManagedSecret())

	if etag := ps.v3ETag(id, testManagedSecret()); etag != "v3-etag-1" {
		t.Fatalf("expected the remembered v3 ETag, got %q", etag)
	}
	if etag := ps.v3ETag(id, nil); etag != "" {
		t.Fatalf("expected no v3 ETag for a missing managed Secret, got %q", etag)
	}
	edited := testManagedSecret()
	edited.ResourceVersion = "11"
	if etag := ps.v3ETag(id, edited); etag != "" {
		t.Fatalf("expected no v3 ETag for an edited managed Secret, got %q", etag)
	}
	if etag := ps.v3ETag(testIdentity(testTokenRV, 2), testManagedSecret()); etag != "" {
		t.Fatalf("expected no v3 ETag after a spec change, got %q", etag)
	}
	if etag := ps.v3ETag(testIdentity("token-rv-2", 1), testManagedSecret()); etag != "" {
		t.Fatalf("expected no v3 ETag after a token change, got %q", etag)
	}
}

// A v4 download that leaves the managed Secret alone keeps the v3 ETag. One that writes the
// Secret drops it, because the ETag no longer describes what the Secret holds.
func TestPollStateV4SuccessKeepsV3ETagOnlyWhenTheSecretDidNotMove(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordV3Download(id, "v3-etag-1", testManagedSecret())

	ps.recordSuccess(id, testEtag, testManagedSecret())
	if etag := ps.v3ETag(id, testManagedSecret()); etag != "v3-etag-1" {
		t.Fatalf("expected the v3 ETag kept when v4 verified the same Secret, got %q", etag)
	}

	rewritten := testManagedSecret()
	rewritten.ResourceVersion = "11"
	ps.recordSuccess(id, "etag-2", rewritten)
	if etag := ps.v3ETag(id, rewritten); etag != "" {
		t.Fatalf("expected the v3 ETag dropped once v4 rewrote the Secret, got %q", etag)
	}
}

// --- Poll holds: the poll service asking the operator to keep what it has ---

func TestPollStateHoldStartsStreakWithoutCountingFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())
	ps.recordFailure(id)
	ps.recordFailure(id)
	start := now

	if !ps.recordHold(id, 30*time.Second) {
		t.Fatalf("expected the first hold to be honored")
	}
	st, _ := ps.get(testKey)
	if !st.holdLimit.Equal(start.Add(maxHold)) || !st.holdUntil.Equal(start.Add(30*time.Second)) {
		t.Fatalf("expected holdLimit=%v holdUntil=%v, got %v and %v", start.Add(maxHold), start.Add(30*time.Second), st.holdLimit, st.holdUntil)
	}
	if st.failures != 2 || !st.stickyUntil.IsZero() {
		t.Fatalf("expected a hold to leave failures=2 and no sticky window, got %d and %v", st.failures, st.stickyUntil)
	}
	if !ps.held(id) {
		t.Fatalf("expected the hold to be in effect before holdUntil")
	}

	// A later hold in the same streak keeps holdLimit and moves holdUntil.
	now = now.Add(30 * time.Second)
	if ps.held(id) {
		t.Fatalf("expected the hold to end at holdUntil")
	}
	if !ps.recordHold(id, time.Minute) {
		t.Fatalf("expected a hold within maxHold to be honored")
	}
	st, _ = ps.get(testKey)
	if !st.holdLimit.Equal(start.Add(maxHold)) || !st.holdUntil.Equal(now.Add(time.Minute)) {
		t.Fatalf("expected holdLimit=%v holdUntil=%v, got %v and %v", start.Add(maxHold), now.Add(time.Minute), st.holdLimit, st.holdUntil)
	}
}

func TestPollStateHoldNeverRunsPastLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())
	start := now

	ps.recordHold(id, time.Minute)
	now = now.Add(10 * time.Minute)
	if !ps.recordHold(id, 15*time.Minute) {
		t.Fatalf("expected a hold within maxHold to be honored")
	}
	st, _ := ps.get(testKey)
	if want := start.Add(maxHold); !st.holdUntil.Equal(want) {
		t.Fatalf("expected holdUntil capped at the streak limit %v, got %v", want, st.holdUntil)
	}
}

func TestPollStateHoldPastMaxHoldIsRefusedAndClearsTheStreak(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())

	// Three refused holds in a row would be three failures if they counted.
	for i := 0; i < stickyFailureThreshold; i++ {
		if !ps.recordHold(id, maxHold) {
			t.Fatalf("round %d: expected the hold that starts a streak to be honored", i)
		}
		now = now.Add(maxHold)
		if ps.recordHold(id, maxHold) {
			t.Fatalf("round %d: expected a hold at the streak limit to be refused", i)
		}
		st, _ := ps.get(testKey)
		if !st.holdLimit.IsZero() || !st.holdUntil.IsZero() {
			t.Fatalf("round %d: expected the refused hold to clear the streak, got %+v", i, st)
		}
		if ps.held(id) {
			t.Fatalf("round %d: expected no hold in effect after a refused one", i)
		}
	}
	st, _ := ps.get(testKey)
	if st.failures != 0 || !st.stickyUntil.IsZero() {
		t.Fatalf("expected refused holds not to count as failures, got failures=%d stickyUntil=%v", st.failures, st.stickyUntil)
	}
	if _, ok := ps.shouldPoll(id); !ok {
		t.Fatalf("expected shouldPoll=true after refused holds")
	}

	// The next hold starts a fresh streak.
	if !ps.recordHold(id, time.Minute) {
		t.Fatalf("expected the hold after a refused one to start a fresh streak")
	}
	st, _ = ps.get(testKey)
	if want := now.Add(maxHold); !st.holdLimit.Equal(want) {
		t.Fatalf("expected a fresh streak with limit %v, got %v", want, st.holdLimit)
	}
}

func TestPollStateHoldClearedByPollCurrentAndSuccess(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())

	ps.recordHold(id, time.Minute)
	ps.recordPollCurrent(id)
	if st, _ := ps.get(testKey); !st.holdLimit.IsZero() || !st.holdUntil.IsZero() || ps.held(id) {
		t.Fatalf("expected PollCurrent to clear the hold streak, got %+v", st)
	}

	ps.recordHold(id, time.Minute)
	ps.recordSuccess(id, "etag-2", testManagedSecret())
	if st, _ := ps.get(testKey); !st.holdLimit.IsZero() || !st.holdUntil.IsZero() || ps.held(id) {
		t.Fatalf("expected a v4 success to clear the hold streak, got %+v", st)
	}
}

func TestPollStateHoldDoesNotSurviveAnIdentityChange(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	ps.recordSuccess(testIdentity(testTokenRV, 1), testEtag, testManagedSecret())
	ps.recordHold(testIdentity(testTokenRV, 1), time.Minute)

	if ps.held(testIdentity(testTokenRV, 2)) {
		t.Fatalf("expected no hold in effect for another generation")
	}
	ps.recordFailure(testIdentity(testTokenRV, 2))
	if st, _ := ps.get(testKey); !st.holdLimit.IsZero() || !st.holdUntil.IsZero() {
		t.Fatalf("expected the reset for a new identity to clear the hold streak, got %+v", st)
	}
}

func TestPollStateRecordHoldNoOpWhenNoState(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	if !ps.recordHold(testIdentity(testTokenRV, 1), time.Minute) {
		t.Fatalf("expected a hold with no state to be honored")
	}
	if _, ok := ps.get(testKey); ok {
		t.Fatalf("expected no state to be created by recordHold on a missing entry")
	}
}

// The streak limit is jittered, so streaks that began together do not all end in the same
// minute and send every resource to v3 at once.
func TestPollStateHoldLimitJitter(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())
	ps.holdJitterFn = func() time.Duration { return -holdJitter }
	start := now

	ps.recordHold(id, maxHold)
	st, _ := ps.get(testKey)
	if want := start.Add(maxHold - holdJitter); !st.holdLimit.Equal(want) || !st.holdUntil.Equal(want) {
		t.Fatalf("expected holdLimit and holdUntil at %v, got %v and %v", want, st.holdLimit, st.holdUntil)
	}

	now = start.Add(maxHold - holdJitter - time.Second)
	if !ps.recordHold(id, time.Minute) {
		t.Fatalf("expected a hold just before the jittered limit to be honored")
	}
	now = start.Add(maxHold - holdJitter)
	if ps.recordHold(id, time.Minute) {
		t.Fatalf("expected a hold at the jittered limit to be refused")
	}
}

func TestPollStateHoldJitterWithinBounds(t *testing.T) {
	for i := 0; i < 1000; i++ {
		if j := uniformJitter(holdJitter); j < -holdJitter || j > holdJitter {
			t.Fatalf("hold jitter %v out of bounds [%v, %v]", j, -holdJitter, holdJitter)
		}
	}
}

// A streak means holds in a row. A failure falls back to v3 anyway, so it ends the streak and
// the next hold starts a fresh one with a full limit.
func TestPollStateFailureClearsTheHoldStreak(t *testing.T) {
	now := time.Unix(1000, 0)
	ps := newTestPollStates(&now)
	id := testIdentity(testTokenRV, 1)
	ps.recordSuccess(id, testEtag, testManagedSecret())

	ps.recordHold(id, time.Minute)
	now = now.Add(10 * time.Minute)
	ps.recordFailure(id)
	if st, _ := ps.get(testKey); !st.holdLimit.IsZero() || !st.holdUntil.IsZero() || ps.held(id) {
		t.Fatalf("expected a failure to clear the hold streak, got %+v", st)
	}

	// Without the failure the streak would end 15 minutes after it began.
	now = now.Add(10 * time.Minute)
	if !ps.recordHold(id, time.Minute) {
		t.Fatalf("expected the hold after a failure to start a fresh streak")
	}
	if st, _ := ps.get(testKey); !st.holdLimit.Equal(now.Add(maxHold)) {
		t.Fatalf("expected a fresh streak with limit %v, got %v", now.Add(maxHold), st.holdLimit)
	}
}
