// Package cache implements a caching family of filters.
//
// A cache miss is not fetched by the filter: it is forwarded to the backend by
// the proxy like any other request, with the filters written after cache()
// applied, and the response is stored on its way back.
package cache
