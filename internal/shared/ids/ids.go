// Package ids generates time-ordered UUIDv7 primary keys.
package ids

import "github.com/google/uuid"

// Zero is used where a nullable reference is part of a unique key (no lot, no bin).
var Zero = uuid.Nil

// New returns a new UUIDv7.
func New() uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		panic(err) // only fails if the system random source fails
	}
	return id
}
