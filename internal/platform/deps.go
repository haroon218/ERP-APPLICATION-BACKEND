// Package platform pins module dependencies used by packages that are built in parallel.
package platform

import (
	_ "github.com/go-chi/chi/v5"
	_ "github.com/golang-jwt/jwt/v5"
	_ "golang.org/x/crypto/argon2"
)
