package api_keys

import "net/url"

// escapeRawAt makes pgx read a raw '@' in a PostgreSQL URL the way maas-api up to 3.5 did, with net/url. Since
// version 5.11 pgx follows libpq: the first '@' before a '/' ends the credentials, so the rest of a password became
// the host.
//
// net/url ends the credentials at the last '@' and writes the others as %40. Without credentials, a '/' before the
// parameters keeps pgx from taking an '@' in them for that end. A URL that net/url can't read goes to pgx as it is.
//
// The parameters after the '?' stay as they are. pgx is stricter there too, for example it rejects a raw space.
// Its error names the parameter, and a repair here could drop a TLS setting.
func escapeRawAt(databaseURL string) string {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return databaseURL
	}
	if u.User == nil {
		// "maas:2026?a=b@host/db" looks like a host and port too. Without credentials the user is a parameter.
		if u.Path != "" || !u.Query().Has("user") {
			return databaseURL
		}
		u.Path = "/"
	}
	return u.String()
}
