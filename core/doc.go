// Package core is mailhub's mail engine as a library: configuration, SOCKS5 egress, the SQLite message
// store, the NodeSeek Mail (seek.li) client, IMAP IDLE watchers, code/link extraction and the mail HTTP
// API. It does no authentication; the host application wraps Server.Route with its own.
package core
