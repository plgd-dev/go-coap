package server

// ClosingConnectionsLimits returns the closing-connection limits the server
// resolved from its configuration.
func ClosingConnectionsLimits(s *Server) (maxTotal, maxPerPeer int) {
	return s.maxClosingConns, s.maxClosingConnsPerPeer
}
