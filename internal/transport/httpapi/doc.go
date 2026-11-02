// Package httpapi exposes session, authentication, device, content and terminal
// capabilities over HTTP and WebSocket. It owns routes, request validation,
// authentication middleware, wire responses and browser terminal proxying.
//
// app supplies the capabilities through the interfaces in ports.go. This package
// does not open storage or choose concrete persistence implementations.
package httpapi
