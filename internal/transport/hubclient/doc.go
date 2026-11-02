// Package hubclient calls a remote Hub over HTTP and WebSocket. ControlClient
// implements runner.Transport for pairing and control messages; BlobClient
// uploads and downloads content through the Hub's resumable transfer protocol.
//
// Runner identity, reconnect decisions and heartbeat scheduling belong to runner.
// This package owns network requests, wire encoding and transfer verification.
package hubclient
