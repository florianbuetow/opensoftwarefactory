package main

import (
	"net/http"
	"net/netip"
)

// A pod cannot use the browser proxy to borrow the operator's authority.
// In single-node KIND the first host in the pod subnet is the node gateway.
func operatorAccess(next http.Handler, pods netip.Prefix) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || (pods.Contains(peer.Addr().Unmap()) && peer.Addr().Unmap() != pods.Masked().Addr().Next()) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
