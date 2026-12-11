// Package apitest holds black-box tests of the HTTP API: the OpenAPI document in backend/api is
// checked against the routes the real router mounts, and business scenarios are driven over HTTP
// through the real server handler, without calling any service directly.
package apitest
