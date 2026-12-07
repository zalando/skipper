package cache

import "sync"

// Placeholder so the flight tests compile and fail on their assertions;
// the next commit implements flights.

type flight struct{}

type flightMap struct {
	mu sync.Mutex
	m  map[string]*flight
}
