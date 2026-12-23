// Package cache implements a caching family of filters.
//
// A cache miss is not fetched by the filter: it is forwarded to the backend by
// the proxy like any other request, with the filters written after cache()
// applied, and the response is stored on its way back.
//
// Concurrent requests are coalesced with per-key flights. On a miss the first
// request (the leader) goes through the proxy and stores the response, and the
// other requests wait for it, bounded by Options.FlightMaxWait and by their own
// request context, and then read the cache; they never receive the leader's
// response in memory. If nothing was stored (the leader failed, disconnected or
// the response is not cacheable) a waiting request takes over as leader, a
// bounded number of times.
//
// An expired entry is a miss, there is no stale-while-revalidate: the first
// request refreshes it and the others wait for it. A request whose wait ran out
// is served the expired copy, labelled STALE, if it is still stored. In force
// mode an expired entry is kept for staleIfError, and cache() takes no
// swrWindow argument: cache(ttl, errorTTL[, staleIfError[, keyHeaders]]).
//
// Stale-if-error: when the request that refreshes an expired entry sees an
// origin 5xx, or the proxy reports that the origin is unavailable (502, 503 or
// 504: not reachable, timeout, circuit breaker open), it is served the stored
// copy if it expired no longer ago than the staleIfError argument, and the
// requests that waited for it get the same copy. The stored copy is kept: a
// failure, a truncated body or a 304 never overwrites it. Responses that the
// proxy built itself are never stored.
//
// The cache sends no requests of its own: there is no background revalidation,
// no loopback through the listener and no HTTP client.
package cache
