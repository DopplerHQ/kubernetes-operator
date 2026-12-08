package controllers

import (
	"math/rand"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// stickyFailureThreshold is the number of consecutive poll/download failures
	// after which a resource enters v3-only "sticky" mode.
	stickyFailureThreshold = 3
	// stickyBaseDuration is the base window a resource stays in v3-only mode before
	// the poll path is re-probed.
	stickyBaseDuration = time.Hour
	// stickyJitter is the maximum +/- jitter applied to stickyBaseDuration to avoid
	// synchronized re-probes across many resources.
	stickyJitter = 10 * time.Minute
	// maxHold is the base length of one streak of poll holds, the longest it may keep serving
	// the held secrets before v3 refreshes them.
	maxHold = 15 * time.Minute
	// holdJitter is the maximum +/- jitter applied to maxHold. Every resource gets its first
	// hold within one resync of an outage starting, so without it every streak would end in
	// the same minute and send the fleet to v3 at once.
	holdJitter = 5 * time.Minute
)

// pollState is the in-memory, per-resource state that drives poll-first reconciliation.
// It is never persisted (per spec): a controller restart naturally falls back to the v3
// adoption path on the next reconcile.
type pollState struct {
	uid           types.UID // UID of the DopplerSecret the state was recorded for
	generation    int64     // its metadata.generation at the time
	tokenSecretRV string    // resourceVersion of the token Secret the request was made with
	etag          string
	failures      int       // consecutive poll/download failures
	stickyUntil   time.Time // v3-only mode until this instant; zero value = not sticky

	// secretUID and secretRV identify the managed Secret as the operator last wrote it, or
	// last compared it with a download and found it unchanged. A poll "current" can only
	// stand in for a download while the live Secret is still that object at that
	// resourceVersion: anything else has been deleted, restored or edited since.
	secretUID types.UID
	secretRV  string

	// v3ETag is the ETag of the last v3 download that wrote or verified the managed Secret.
	// It is kept here, apart from the version annotation that drives deployment reloads: a
	// Secret last written through v4 carries a local version the server would never match,
	// and a Secret whose data is unchanged is not rewritten to carry a new ETag.
	v3ETag string

	// holdLimit is when the current streak of poll holds must end, and holdUntil is when its
	// latest hold ends. Both are zero when no streak is active. A hold is the poll service
	// asking the operator to keep the secrets it has rather than fall back to v3, so an
	// outage of the poll service does not send every operator to the API at once.
	holdLimit time.Time
	holdUntil time.Time
}

// clearHold ends any streak of poll holds.
func (st *pollState) clearHold() {
	st.holdLimit = time.Time{}
	st.holdUntil = time.Time{}
}

// holds reports whether managedSecret is the object, at the resourceVersion, recorded in the
// state.
func (st *pollState) holds(managedSecret *corev1.Secret) bool {
	return managedSecret != nil && st.secretRV != "" &&
		st.secretUID == managedSecret.UID && st.secretRV == managedSecret.ResourceVersion
}

// matches reports whether the state was recorded for the spec and token id carries.
func (st *pollState) matches(id pollIdentity) bool {
	return st.generation == id.generation && st.tokenSecretRV == id.tokenSecretRV
}

// pollIdentity names a DopplerSecret and the inputs its poll state is only valid for.
//
// The DopplerSecret CRD has the status subresource, so the API server moves
// metadata.generation on every spec change and on nothing else. Everything in the spec that
// shapes the request or the managed secret is therefore covered by the generation. The one
// input outside the spec is the token Secret, whose resourceVersion moves on an in-place
// credential rotation. It is empty for OIDC with the identity in the spec, which has no token
// Secret.
type pollIdentity struct {
	key           types.NamespacedName // the DopplerSecret's namespace and name
	uid           types.UID
	generation    int64
	tokenSecretRV string
}

// pollStates is a concurrency-safe map of DopplerSecret namespace/name -> pollState. The
// operator sets no finalizer, so it sees a deleted DopplerSecret as NotFound with nothing but
// the name to go by, and the name is what evict takes. Each entry holds the UID it was
// recorded for: an object recreated under the same name has a new UID, which drops the entry,
// so it takes the v4 adoption path again.
// Poll-first reconcile assumes a single writer (leader election enabled); multiple concurrent writers/replicas would only cause redundant polls/downloads, not data corruption, since each write is a full create/update of the managed secret, not a partial merge.
type pollStates struct {
	sync.Mutex
	m map[types.NamespacedName]*pollState

	// nowFn, jitterFn and holdJitterFn are injectable for deterministic testing of sticky
	// expiry and hold streak limits.
	nowFn        func() time.Time
	jitterFn     func() time.Duration
	holdJitterFn func() time.Duration
}

// newPollStates builds a pollStates with the real clock and randomized sticky and hold jitter.
func newPollStates() *pollStates {
	return &pollStates{
		m:            map[types.NamespacedName]*pollState{},
		nowFn:        time.Now,
		jitterFn:     defaultStickyJitter,
		holdJitterFn: defaultHoldJitter,
	}
}

// defaultStickyJitter returns a random jitter in [-stickyJitter, +stickyJitter].
func defaultStickyJitter() time.Duration {
	return uniformJitter(stickyJitter)
}

// defaultHoldJitter returns a random jitter in [-holdJitter, +holdJitter].
func defaultHoldJitter() time.Duration {
	return uniformJitter(holdJitter)
}

// uniformJitter returns a random duration in [-maxJitter, +maxJitter].
func uniformJitter(maxJitter time.Duration) time.Duration {
	// #nosec G404 -- the jitter only spreads v4 re-probes and v3 refreshes across resources,
	// so it does not need to be unpredictable.
	return time.Duration(rand.Int63n(int64(2*maxJitter+1))) - maxJitter
}

// get returns the state kept under a DopplerSecret's namespace and name, if present.
func (ps *pollStates) get(key types.NamespacedName) (*pollState, bool) {
	ps.Lock()
	defer ps.Unlock()
	st, ok := ps.m[key]
	return st, ok
}

// current returns the state for the object id names. State left by an earlier object of the
// same name, which has a different UID, is dropped. Callers must hold the lock.
func (ps *pollStates) current(id pollIdentity) (*pollState, bool) {
	st, ok := ps.m[id.key]
	if ok && st.uid != id.uid {
		delete(ps.m, id.key)
		return nil, false
	}
	return st, ok
}

// shouldPoll reports whether the poll endpoint should be consulted for this resource.
// It returns the stored etag (copied out under the lock) and ok=true only when: state
// exists, identity+generation match, an etag is present, and the resource is not
// currently sticky. Returning the etag by value (rather than a *pollState pointer) keeps
// callers from dereferencing shared mutable state outside the mutex.
func (ps *pollStates) shouldPoll(id pollIdentity) (etag string, ok bool) {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	if !exists {
		return "", false
	}
	if !st.matches(id) {
		return "", false
	}
	if st.etag == "" {
		return "", false
	}
	if ps.nowFn().Before(st.stickyUntil) {
		return "", false
	}
	return st.etag, true
}

// shouldAttemptAdoption reports whether a v4 adoption download should be attempted for a
// resource that is not currently poll-eligible. Adoption is eligible when either no state
// exists yet, or a state exists that has never produced a usable etag and is not currently
// sticky. This lets a transient first-adoption failure be retried on subsequent reconciles
// instead of permanently locking the resource onto v3. The sticky window is honored
// identically to shouldPoll, so a resource told to stop by a 501 backs off the same way as
// one that failed three times in a row (as it does against a server without v4, which
// answers 404). Both are re-probed once the sticky window expires (a server can gain v4
// support after the operator was rolled out, e.g. a feature-flag flip) rather than being
// permanently excluded. The check runs entirely under the lock.
func (ps *pollStates) shouldAttemptAdoption(id pollIdentity) bool {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	if !exists {
		return true
	}
	if !st.matches(id) {
		// The spec or the token changed: the stored state is stale; adopt afresh.
		return true
	}
	// Only resources that have never produced a usable etag take the adoption path;
	// once an etag exists, ongoing change detection flows through shouldPoll instead.
	if st.etag != "" {
		return false
	}
	// Back off while sticky (after 3 consecutive failures, or a 501).
	if ps.nowFn().Before(st.stickyUntil) {
		return false
	}
	return true
}

// held reports whether a poll hold is in effect for this identity, so the poll request is
// skipped and the managed Secret kept as it is. The caller still checks shouldPoll and
// managedSecretVerified first: a hold never covers a missing or edited managed Secret.
func (ps *pollStates) held(id pollIdentity) bool {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	return exists && st.matches(id) && ps.nowFn().Before(st.holdUntil)
}

// recordHold records a poll hold with the server's delay and reports whether to honor it. A
// hold starts a streak if none is active, whose limit is now+maxHold +/- holdJitter, and lasts
// until now+delay, but never past that limit. A hold that arrives at or after the limit is
// refused: the streak is cleared, so the next hold starts a fresh one, and the caller falls
// back to v3 for this cycle. During a long outage the managed Secret is thus refreshed through
// v3 every 10 to 20 minutes rather than on every resync, at times spread across resources.
// Holds never count towards sticky mode, the refused one included. Like recordPollCurrent it
// creates no entry, and a missing one honors the hold.
func (ps *pollStates) recordHold(id pollIdentity, delay time.Duration) bool {
	ps.Lock()
	defer ps.Unlock()
	st, ok := ps.current(id)
	if !ok {
		return true
	}
	now := ps.nowFn()
	if st.holdLimit.IsZero() {
		st.holdLimit = now.Add(maxHold + ps.holdJitterFn())
	}
	if !now.Before(st.holdLimit) {
		st.clearHold()
		return false
	}
	st.holdUntil = now.Add(delay)
	if st.holdUntil.After(st.holdLimit) {
		st.holdUntil = st.holdLimit
	}
	return true
}

// managedSecretVerified reports whether managedSecret is still the object, at the
// resourceVersion, that the operator last wrote or last compared with a download. It is false
// for a missing Secret and for one the operator has not recorded under this identity.
func (ps *pollStates) managedSecretVerified(id pollIdentity, managedSecret *corev1.Secret) bool {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	return exists && st.matches(id) && st.holds(managedSecret)
}

// managedSecretChanged reports whether a managed Secret is on record for this identity and
// managedSecret is not that object at that resourceVersion: it has been deleted, replaced,
// restored or edited since. It is false when nothing is on record, as on the first reconcile
// after a restart.
func (ps *pollStates) managedSecretChanged(id pollIdentity, managedSecret *corev1.Secret) bool {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	return exists && st.matches(id) && st.secretRV != "" && !st.holds(managedSecret)
}

// v3ETag returns the ETag to send as If-None-Match on a v3 download, or "" when there is
// none to trust. The ETag is only good while managedSecret is still as the v3 download that
// returned it left it: after any other change a 304 would leave that change in place.
func (ps *pollStates) v3ETag(id pollIdentity, managedSecret *corev1.Secret) string {
	ps.Lock()
	defer ps.Unlock()
	st, exists := ps.current(id)
	if !exists || !st.matches(id) || !st.holds(managedSecret) {
		return ""
	}
	return st.v3ETag
}

// recordSuccess records a successful v4 adoption or changed-download: the new etag and the
// managed Secret as written or verified. It clears failures and any hold streak, and marks
// the resource non-sticky. A remembered v3 ETag is kept only if the managed Secret has not
// moved since.
func (ps *pollStates) recordSuccess(id pollIdentity, etag string, managedSecret *corev1.Secret) {
	ps.Lock()
	defer ps.Unlock()
	st := ps.resetForIdentity(id)
	if !st.holds(managedSecret) {
		st.v3ETag = ""
	}
	st.etag = etag
	st.failures = 0
	st.stickyUntil = time.Time{}
	st.clearHold()
	st.secretUID = managedSecret.UID
	st.secretRV = managedSecret.ResourceVersion
}

// recordV3Download notes the managed Secret as written or verified by a v3 download, and the
// ETag that download carried. The failure count and any sticky window are left as they are.
//
// A poll etag is only trusted for a Secret that a v4 download wrote or verified. It is kept
// when v3 leaves that same revision in place, and dropped when v3 wrote the Secret or found
// it changed, so the next cycle downloads through v4 rather than polling.
func (ps *pollStates) recordV3Download(id pollIdentity, v3ETag string, managedSecret *corev1.Secret) {
	ps.Lock()
	defer ps.Unlock()
	st := ps.resetForIdentity(id)
	if !st.holds(managedSecret) {
		st.etag = ""
	}
	st.v3ETag = v3ETag
	st.secretUID = managedSecret.UID
	st.secretRV = managedSecret.ResourceVersion
}

// recordPollCurrent clears the consecutive-failure count (and any sticky window and hold
// streak) after a PollCurrent response, preserving the existing etag/identity/generation.
// Without this, a "current" response between two failures would let the failure count keep
// climbing across otherwise-healthy poll cycles, so "3 consecutive failures" would not
// actually require consecutiveness. Creates no new entry: PollCurrent is only ever observed for a resource
// that already has state (shouldPoll requires it), so a missing entry here is a no-op.
func (ps *pollStates) recordPollCurrent(id pollIdentity) {
	ps.Lock()
	defer ps.Unlock()
	st, ok := ps.current(id)
	if !ok {
		return
	}
	st.failures = 0
	st.stickyUntil = time.Time{}
	st.clearHold()
}

// resetForIdentity resets an existing entry to the given identity/generation with a clean
// slate (empty etag, zero failures, non-sticky, no hold) when the stored identity/generation
// is stale. Callers must hold the lock. Returns the (possibly newly reset) state.
func (ps *pollStates) resetForIdentity(id pollIdentity) *pollState {
	st, ok := ps.current(id)
	if !ok || !st.matches(id) {
		st = &pollState{
			uid:           id.uid,
			generation:    id.generation,
			tokenSecretRV: id.tokenSecretRV,
		}
		ps.m[id.key] = st
	}
	return st
}

// recordFailure increments the consecutive failure count for a resource, creating a state
// entry if one does not yet exist. If the stored identity/generation is stale (differs from
// the current one), the entry is first reset to the current identity/generation with a
// clean slate before counting, so failure counting always accrues against the resource's
// current identity rather than restarting silently against stale state forever (a stale
// entry is otherwise never adopted-over, since adoption reads etag=="" as "never adopted"
// only for freshly-reset state). When the failure count reaches the threshold, the resource
// enters sticky (v3-only) mode. A failure also ends any hold streak: a streak means holds in
// a row, and every failure already falls back to v3. It returns whether the resource is now
// sticky.
func (ps *pollStates) recordFailure(id pollIdentity) bool {
	ps.Lock()
	defer ps.Unlock()
	st := ps.resetForIdentity(id)
	st.clearHold()
	st.failures++
	if st.failures >= stickyFailureThreshold {
		st.stickyUntil = ps.stickyExpiry()
		return true
	}
	return false
}

// recordUnsupported puts a resource into sticky mode at once, for a server that answered
// 501. The design reserves 501 as the server's signal to stop using v4. No server sends it
// today: one with v4 switched off answers 404, which recordFailure counts instead. A state
// entry is created if one does not yet exist (and a stale one reset first, mirroring
// recordFailure). Sticky here is symmetric with every other failure mode: after the sticky
// window expires, shouldAttemptAdoption re-probes v4, so the resource resumes v4 once the
// server stops answering 501 instead of being permanently excluded.
func (ps *pollStates) recordUnsupported(id pollIdentity) {
	ps.Lock()
	defer ps.Unlock()
	st := ps.resetForIdentity(id)
	st.stickyUntil = ps.stickyExpiry()
}

// evict removes any state kept under a DopplerSecret's namespace and name. A nil receiver is
// a no-op so callers never need to nil-check before calling.
func (ps *pollStates) evict(key types.NamespacedName) {
	if ps == nil {
		return
	}
	ps.Lock()
	defer ps.Unlock()
	delete(ps.m, key)
}

// stickyExpiry computes now + stickyBaseDuration +/- jitter. Callers must hold the lock.
func (ps *pollStates) stickyExpiry() time.Time {
	return ps.nowFn().Add(stickyBaseDuration + ps.jitterFn())
}
