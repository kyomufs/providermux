package gateway

import (
	"context"
	"net/http"
	"time"

	"providermux/internal/provider"
)

// RetryPolicy is how many times one client request may reach the provider.
//
// It is the gateway's answer to a refusal the client cannot answer itself: the
// free lane's counter is spent per source address, the client cannot leave its
// address, and its own policy does not repeat the refusal
// (isRetryable(QuotaExceeded) is false in the reference client). One attempt is
// the historical behaviour and stays the default.
type RetryPolicy struct {
	// Attempts is the TOTAL number of upstream requests. 1 disables retrying.
	Attempts int
	// Delay is the pause before the second attempt; every further attempt waits
	// this much longer again.
	Delay time.Duration
}

// attempts is the number of attempts, never below one.
func (p RetryPolicy) attempts() int {
	if p.Attempts < 1 {
		return 1
	}
	return p.Attempts
}

// rotationRefreshTimeout bounds the address re-read that follows a rotation.
//
// The re-read is two HTTPS requests over the new exit, and it sits inside the
// client's request: a slow echo must not turn a repeat into a hang. A failure
// leaves the cached address in place, which costs a stale label and a session
// identifier that is reused where it was never spent — neither breaks the
// request.
const rotationRefreshTimeout = 5 * time.Second

// transportRotationTimeout bounds one probe walk after a transport failure.
//
// A rotation walks several nodes and each probe has its own timeout; the
// five-second address re-read budget would cut the walk off after one slow
// candidate while healthy nodes remain further down the list. The rotator
// carries the same thirty-second bound, so this wrapper lets the walk finish
// its own budget instead of ending it early.
const transportRotationTimeout = 30 * time.Second

// rotationTries bounds how many nodes one rotation walks through.
//
// A NODE IS NOT AN ADDRESS, and this is measured, not supposed: three different
// nodes of the same subscription were found to exit from one address
// (72.56.82.193 on 2026-11-19). Switching the node is therefore only a proposal
// — the address is the fact — and the honest loop asks for another node while
// the exit has not moved. The bound exists because every try costs the client a
// probe, and an exit that refuses to move at all must end in a verbatim refusal
// rather than in a hang.
//
// Three was too small for real pools: on 2026-12-07, three consecutive nodes
// (Cambodia, Paraguay, Myanmar) all left from 79.127.185.8, and a fourth node
// that did move was never tried. Sixteen covers a cluster behind one NAT while
// the request's own QuotaWalk deadline still bounds the total wait.
const rotationTries = 16

// backoff waits before repeating a request that just failed, and reports
// whether the client is still there. A client that has gone away cancels the
// wait, and the loop returns through the ordinary failure path.
func (h *Handler) backoff(ctx context.Context, failed int) bool {
	wait := h.Retry.Delay * time.Duration(failed)
	// A proxy walk can visit hundreds of nodes. Linear growth would turn the
	// last hops into minutes of waiting for a pool that is already exhausted;
	// the cap keeps the cost of a hopeless walk bounded.
	if wait > 2*time.Second {
		wait = 2 * time.Second
	}
	if wait <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// rotateAfterTransport moves the exit after the path itself failed.
//
// A connection error is the one other failure the client cannot fix: the
// provider never answered, so the request may be sent again, and a dead proxy
// node is the likely reason a deployment that normally works stopped. The node
// is not burned — a timeout is not a spent quota — and a rotation that finds
// nothing live leaves the caller to retry the same exit.
func (h *Handler) rotateAfterTransport(ctx context.Context, id provider.ID) bool {
	if h.Rotate == nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, transportRotationTimeout)
	defer cancel()
	next, err := h.Rotate(cctx)
	if err != nil {
		h.warn("egress: rotating after a transport failure: %v", err)
		return false
	}
	h.refreshAddressFor(id)
	h.warn("egress: transport failure, moved to %q", next)
	return true
}

// rotateAfterQuota asks for a different exit address and reports whether the
// request may be repeated.
//
// The decision is narrow on purpose. A quota refusal is the one the free lane
// keys to the source address, so it is the one a new exit answers. A key
// refusal, a malformed request, a content refusal and an upstream outage are
// all answered the same way from any address, and repeating them would only
// spend traffic.
//
// spent is the address the refusal came from. The rotation repeats while the
// observed address has not moved: a spent address is what the repeat must avoid,
// and the node name says nothing about it.
func (h *Handler) rotateAfterQuota(ctx context.Context, id provider.ID, node, spent string, failure provider.Failure) bool {
	if h.Rotate == nil || !failure.QuotaRejected {
		return false
	}
	// The node that answered the refusal is spent. Record that before asking
	// for a replacement: a rotation that fails to find a live node must not
	// leave the spent one looking healthy to the next request, and the decision
	// has to survive a restart.
	//
	// node is the selector member THIS request travelled through. Two sessions
	// can be in flight at once, and the group may already point at the node the
	// other one selected; burning that node would spend a server nobody proved
	// spent.
	if err := h.burnNode(ctx, node, "provider quota exhausted"); err != nil {
		h.warn("egress: recording the spent node: %v", err)
	}
	for try := 1; try <= rotationTries; try++ {
		if err := ctx.Err(); err != nil {
			h.warn("egress: rotation after a quota refusal stopped: %v", err)
			return false
		}
		name, err := h.Rotate(ctx)
		if err != nil {
			h.warn("egress: rotation after a quota refusal: %v", err)
			return false
		}

		// The next attempt leaves from an address nobody has measured yet. The
		// address is asked for NOW rather than at the next natural refresh: the
		// provider's lane bookkeeping and the request's own session identifier
		// are both keyed by it, and a stale value would describe the attempt
		// wrongly — and would make this loop blind to a node that shares the
		// address it must leave.
		next := ""
		resolver := h.addressesFor(id)
		if fresher, ok := resolver.(FreshResolver); ok {
			rctx, cancel := context.WithTimeout(ctx, rotationRefreshTimeout)
			addr, ferr := fresher.Fresh(rctx)
			cancel()
			if ferr != nil {
				// Fresh does not hand back the last known address, because that
				// address describes the node just left. Leaving next empty makes
				// the switch below repeat rather than rotate again: a second
				// rotation would burn another node on an observation that never
				// arrived.
				h.warn("egress: the new exit's address was not observed: %v", ferr)
			} else {
				next = addr
			}
		} else if refresher, ok := resolver.(AddressRefresher); ok {
			rctx, cancel := context.WithTimeout(ctx, rotationRefreshTimeout)
			refresher.Refresh(rctx)
			cancel()
			next = h.addressFor(id)
		} else {
			// A resolver that cannot be asked to look again still reports what
			// it knows. Keeping the old comparison is the honest fallback: it
			// may be stale, but the caller has no better observation.
			next = h.addressFor(id)
		}
		switch {
		case next != "" && next == spent:
			h.warn("egress: node %q exits from the spent address %s; asking for another", name, next)
			continue
		case next == "":
			// The exit moved but the observation did not arrive — the trace
			// endpoint is the first thing a slow node fails at. Repeating is
			// still the better answer than the refusal: the node did change,
			// and the counter may well have moved with it.
			h.warn("egress: rotated to %q after a quota refusal; the new address was not observed; repeating the request", name)
			return true
		default:
			h.warn("egress: rotated to %q (%s → %s) after a quota refusal; repeating the request", name, spent, next)
			return true
		}
	}
	return false
}

// burnNode records a spent node, preferring the name the request travelled
// through. A deployment without the name-aware hook falls back to the old
// "whatever the exit points at" verdict.
func (h *Handler) burnNode(ctx context.Context, node, reason string) error {
	if h.BurnNode != nil && node != "" {
		return h.BurnNode(ctx, node, reason)
	}
	if h.Burn != nil {
		return h.Burn(ctx, reason)
	}
	return nil
}

// failNode is burnNode for a transport failure.
func (h *Handler) failNode(ctx context.Context, node, reason string) error {
	if h.FailNode != nil && node != "" {
		return h.FailNode(ctx, node, reason)
	}
	if h.Fail != nil {
		return h.Fail(ctx, reason)
	}
	return nil
}

// retryableRefusal reports whether the SAME request from the SAME exit may
// succeed if it is repeated.
//
// A quota is explicitly not one of them: its counter does not move, and the
// repeat that helps is the one from another address, which is a different
// decision (rotateAfterQuota). What is left is the provider being briefly
// unable to answer, which the client would retry itself if it retried at all.
func retryableRefusal(f provider.Failure) bool {
	if f.QuotaRejected {
		return false
	}
	switch f.Status {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		529: // the non-standard "site is overloaded" the provider's edge uses
		return true
	}
	return false
}
