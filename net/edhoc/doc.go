// Package edhoc provides credentials for EDHOC, the Ephemeral Diffie-Hellman
// Over COSE key exchange defined in RFC 9528.
//
// # Credentials
//
// Each side has a Credential (CRED_I or CRED_R), identified on the wire by an
// IDCred (ID_CRED_I or ID_CRED_R). Deciding whether a peer's credential is one
// the application trusts for a connection is up to the application (RFC 9528,
// Appendix D). That matters most when the peer sends its credential by value,
// in an x5chain (IDCred.X5Chain) or kccs (IDCred.KCCS): anyone can send a
// credential, so it must be checked against a trust anchor or a list of known
// keys before it is used.
//
// Credentials can be raw public keys in a CWT Claims Set (NewCCS, ParseCCS) or
// X.509 certificates (NewX509); any other form can be used by filling in a
// Credential directly.
package edhoc
