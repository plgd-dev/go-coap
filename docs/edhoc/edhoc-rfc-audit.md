# EDHOC RFC conformance audit

Scope: the EDHOC stack as it will land on `feat/oscore-edhoc` — #823 (CBOR, cipher suites), #861 (credentials), #862 (handshake, session), #824/#908 (OSCORE allowlist, session contexts), #910 (CoAP responder and initiator), #911 (EDHOC error response in the transports) — including the review fixes pushed to #861, #862 and #908. Audited tree: `feat/oscore-edhoc` 5d2f4d46 with the open PRs of the stack applied.

Method: every normative statement (MUST, MUST NOT, SHALL, SHOULD, SHOULD NOT, RECOMMENDED) of RFC 9528 that applies to an implementation, RFC 9668, the RFC 9360 and COSE_Key rules for credentials, and the RFC 8613 identifier rules, was traced to code and tests. Behaviour that was unclear was checked with temporary probe tests. `go test ./net/edhoc/... ./net/oscore/... ./udp/... ./tcp/...` passes on the audited tree.

The OSCORE side of RFC 9668 that is already on the branch (the EDHOC option, the incoming request hook, the 4.00 and 4.02 answers) is in the [OSCORE audit](../oscore/oscore-rfc-audit.md), next to the RFC 8613 requirements.

## Summary

The core `net/edhoc` handshake conforms to RFC 9528: deterministic CBOR, identifier encoding, the key schedule (every Figure 6 value against RFC 9529 trace 2, full trace 1 and trace 2 handshakes), message processing and error messages, MTI suites 2 and 3, public key validation, and interop with lakers, uoscore and libedhoc. No requirement of RFC 9528 §3–§4 is broken.

One MUST was violated, in the CoAP adapter: the Responder answered a received EDHOC error message with another one (B-1, fixed in #910). The other findings are partial implementations, ordering issues, and API or documentation gaps.

| ID | Severity | RFC | Finding | Belongs to | Status |
|---|---|---|---|---|---|
| B-1 | high | 9528 §6, §6.1 | CoAP Responder answers a received error message (also ERR_CODE 0) with ERR_CODE 1 | #910 | fixed in #910 |
| B-2 | medium | 9528 §5.3.3, §5.5.3; 9668 §4.1.3 | CoAP Initiator never sends an error message (message_2/message_4 failure, C_R == C_I) | #910 | fixed in #910 |
| C-1 | low–medium | 9668 §3.3.1 step 1 | EDHOC option without OSCORE gets no 4.00 under PlaintextDisabled without OSCORE error responses, or for NON | #824 | fixed in #824 |
| D-1 | low–medium | 9528 §9.8 | Ephemeral keys and PRK_2e kept after their last use | #862 | fixed in #915 |
| D-2 | low–medium | RFC 9052 §7.1; 9528 §9.2 | COSE_Key `alg`/`key_ops` ignored; a key declared for ECDH is accepted for signatures and vice versa | #861 | fixed in #937 |
| C-3 | low | 9528 §3.3, A.2.3; 9668 §4.1.1 | Peer connection ID length checked only after the handshake (5.00 instead of 4.00) | #910 | fixed in #910 |
| B-3 | low | 9528 §6.3, Table 3 | Application error codes passed through unrestricted (code 2 after message_1, code 3 at message_1, reserved codes) | #862 | fixed in #915 |
| B-4 | low | 9528 §5.2.3, §9.2 | X25519 low-order G_X detected only when writing message_2 | #862 | open |
| B-5 | low | 9528 §5.1 | Error message after a completed session when the OSCORE context cannot be added | #910 | fixed in #910 |
| B-6 | low | 9528 §6.4 | ERR_CODE 3 not excluded for unsupported ID_CRED types; the example does it | #862 | fixed in #915 |
| C-4 | low | 9668 §3.3.1 step 4 | Combined request with message_4 configured does not abort the pending session | #910 | fixed in #910 |
| C-5 | low | 9668 §3.3.1 | Combined request failure may carry ERR_CODE 3 or an application code instead of 1 | #911 | fixed in #911 |
| D-3 | low | 9360 §2; 9528 §9.3 | x5t always SHA-256/64; no parser for a received x5t | #861 | open |
| D-4 | low (MAY) | 9528 §3.7 | Compressed EC2 COSE_Key (y = bool) rejected | #861 | open |
| D-5 | low | — (robustness) | Typed-nil key from PeerCredential panics | #862 | fixed in #862 |
| D-6 | low | 9528 §9.7 | No built-in Echo/address check before the Responder spends ECDH on message_1 | #910 | open |
| A-1 | low | 9528 §3.5.3 | One credential per ID_CRED lookup; non-unique kids cannot be tried | #862 | open |
| A-2 | low (info) | 9528 App. G | PLAINTEXT_2 longer than 255·hash_length unsupported | #862 (doc) | open |
| A-3 | low | 9528 §3.1 | KCCS does not check its argument | #861 | open |

The Status column says where a finding is fixed. A pull request that fixes one changes its row to "fixed in #NNN".

## Feature support

| Feature | RFC | Support | PR |
|---|---|---|---|
| Methods 0–3 (signature and static DH, both sides) | 9528 §3.2 | yes | #862 |
| Cipher suites 0–6 and 24 (MTI 2 and 3) | 9528 §3.6, §7 | yes | #823 |
| Suite 25 and the SHAKE suites | 9528 §10.2 | no | — |
| Credentials: X.509 (x5chain, x5t) and CCS (kid) | 9528 §3.5; 9360 | yes; x5t only SHA-256/64 (D-3) | #861 |
| Credentials: CWT, C509 | 9528 §3.5 | no | — |
| Compressed EC2 COSE_Key (y = bool) | 9528 §3.7 (MAY) | no (D-4) | — |
| EAD items, padding, critical unknown EAD | 9528 §3.8 | yes | #862 |
| message_4 | 9528 §5.5 | yes, optional on both sides | #862, #910 |
| Error messages: sending | 9528 §6 | yes; not for a message_2 that fails before C_R is decrypted | #862, #910 |
| Wrong selected cipher suite and one retry | 9528 §6.3 | yes | #862, #910 |
| PLAINTEXT_2 longer than 255·hash_length | 9528 App. G | no (A-2) | — |
| EDHOC-Exporter and EDHOC-KeyUpdate | 9528 §4.2 | yes | #862 |
| OSCORE context from a session | 9528 App. A.1 | yes, added as a session context | #862, #908, #910 |
| CoAP transport, forward message flow (Initiator is the client) | 9528 App. A.2.1 | yes, UDP, DTLS, TCP, TLS | #910 |
| CoAP transport, reverse message flow | 9528 App. A.2.2 | no | — |
| Combined EDHOC + OSCORE request: server | 9668 §3.3 | yes | #824, #908, #910, #911 |
| Combined EDHOC + OSCORE request: client | 9668 §3.2 | yes; §3.2.2 Step 3.1 abort implemented (`ErrEDHOCCombinedPayloadTooLarge`, `MaxUnfragmentedSize`), the sequential fallback (MAY) is not | — |
| EDHOC option without OSCORE answered with 4.00 | 9668 §3.3.1 | yes | #824 |
| 4.01 with Echo before message_1 is processed | 9528 §9.7 (MAY) | no (D-6) | — |
| Web linking of the EDHOC resource | 9668 §6 | no | — |

## RFC 9528 §3–§4 (protocol elements, key derivation)

No Violated or Missing requirement. Verified: deterministic CBOR (encoder shortest heads; decoder rejects non-shortest, indefinite, unsorted/duplicate map keys — internal/cbor/cbor.go:49-62,178,197,439-463); METHOD 0–3 (edhoc.go:19-43,194; message1.go:138-141); connection ID int/bstr rule both ways (internal/cbor/cbor.go:108-113,311-329); C_R≠C_I and OSCORE Recipient ID mapping (message2.go:26,168; session.go:119,132-140); coap/ picks C_x not colliding with existing Recipient IDs (coap/responder.go:198-219, coap/initiator.go:81-95); ID_CRED exposure to app (edhoc.go:102-112, handshake.go:130-136); key type per method/suite (edhoc.go:217-240, handshake.go:150-159); X.509 CRED as bstr(DER) (credential.go:259); CCS untagged + cnf required (credential.go:285,300,332-344); ID_CRED header map any order, non-empty, no duplicates (internal/cbor/cbor.go:350-384); compact kid iff {4:kid} in PLAINTEXT_2/3 only, full map in context_x/Sig_structure (credential.go:200-217; handshake.go:217,226,244); MAC length ≥ 8 and suites 0–6, 24 vs IANA (internal/suites/suites.go:74-196); compact G_X/G_Y decoding with on-curve and range checks (suites.go:290-319); fresh ephemeral per handshake (handshake.go:57-66); EAD encoding, critical unknown EAD → ERR_CODE 1 and abort, padding ignored but kept in transcript (ead.go:13-63; message1.go:156,164; message2.go:174; message3.go:108; message4.go:50); Extract/Expand, all Figure 6 labels/PRKs/contexts/lengths, mac_length_x per method, context_2/3, TH_2/3/4 (kdf.go:12-38; handshake.go:167-263,302; transcript.go:9-28); Exporter (label uint) and KeyUpdate clearing old keys (session.go:39-92).

RFC 9529: trace 1 (method 0, suite 0, x5t) and trace 2 (method 3, suite 2, CCS, C_I=-24, incl. KeyUpdate) end to end; each Figure 6 value and TH separately (kdf_test.go); invalid message_1/message_2 and invalid-point examples (handshake_test.go, internal/suites/suites_test.go); interop with lakers, uoscore, libedhoc.

Findings:
- A-1 (low, §3.5.3): PeerCredential returns one Credential; with non-unique kids the application cannot offer several candidates and a mismatch looks like a forged MAC/signature. Fix: document choosing by other context, or add a multi-candidate callback.
- A-2 (low, informational, App. G): PLAINTEXT_2 longer than 255·hash_length is rejected ("PLAINTEXT_2 is too long", message2.go:82-85,129-133). Optional in the RFC; limits large by-value credentials in message_2. Fix: document the limit or implement App. G.
- A-3 (low, §3.1): KCCS does not check its argument (documented, credential.go:92-97); a non-deterministic CCS is sent and the peer rejects it late. Fix: check with ParseCCS/deterministic decode in KCCS or Config.check.

## RFC 9528 §5–§6 (message processing, error messages)

OK in the net/edhoc state machine: messages handled in protocol state order, duplicates and wrong-state calls rejected (ErrWrongState, no error message for it); message_1..4 formats and processing steps in order; SUITES_I in preference order with the selected suite last, a single suite as int, retry with the most preferred suite of SUITES_R, no reordering; fresh ephemeral key per message_1/message_2; selected-suite check (message1.go:62-79); TH_2/3/4, MAC_2/3 contexts and lengths, COSE_Sign1 and COSE_Encrypt0 inputs; no keys persisted before the peer is authenticated; message_4 configurable; every failure aborts through fail() and yields an *Error; ERR_CODE 0 never sent; code 1 info is a tstr; code 2 SUITES_R rules; code 3 carries true on send and receive; a received error message is never answered by the library (ErrorMessage(*PeerError) is nil) and a malformed one is not answered either.

Findings:
- B-1 (high, §6 and §6.1 MUST NOT): the CoAP Responder answers a received EDHOC error message with one. coap/coap.go:93-99 errorMessage turns every error that is not *edhoc.Error, including *edhoc.PeerError, into ERR_CODE 1; it is used for message_1 (coap/responder.go:178), message_3 (:296) and the combined request (:385). An ERR_CODE 0 error message sent in place of message_3 is answered 4.00 with an ERR_CODE 1 payload. This undoes the core fix in #862 at the CoAP layer. Fix: return no EDHOC payload for a *PeerError (use edhoc.ErrorMessage(err) and send 4.00 without payload, or no reply); add coap tests that send error messages as message_1 and message_3.
- B-2 (medium, §5.3.3 / §5.5.3 MUST, App. A.2.1): over CoAP the Initiator never sends an error message when message_2 or message_4 fails (documented, coap/initiator.go:58-62); same as C-2.
- B-3 (low, §6.3 and Table 3): an application *Error is passed through with any code: code 2 from PeerCredential goes out in reply to message_2/message_3, code 3 from GetConfig in reply to message_1, and reserved codes are encoded (handshake.go:140-143, errors.go:119-142). Fix: map code 2 outside message_1 and code 3 at message_1 to code 1; map unknown codes to 1, or document that the application owns the choice.
- B-4 (low, §5.2.3 / §9.2 ordering): an X25519 low-order G_X passes ReadMessage1 and reaches GetConfig; it is rejected only in WriteMessage2 (stdlib ECDH), and CoAP answers 5.00 instead of a 4.00 client error. Fix: check the point (or compute G_XY) while processing message_1.
- B-5 (low, §5.1 descriptive): after ReadMessage3 succeeds without message_4, a failing addSessionContext (e.g. C_I too long for OSCORE) still sends an EDHOC error message with 5.00. Fix: reject an unusable C_I at message_1 (see C-3), or answer such a local failure without an EDHOC payload.
- B-6 (low, §6.4 MUST NOT): any ErrUnknownCredential becomes code 3, and the package example returns it for an unsupported ID_CRED type (example_test.go verify), which §6.4 forbids. Fix: document that it is only for supported identifier types and change the example.

## RFC 9528 §3.5–3.9, §7 (deduplication), §8 (compliance), §9 (security) and credentials (RFC 9360, CCS/COSE_Key)

Nothing Violated. OK: application reads ID_CRED and must validate the credential itself (PeerCredential is required, edhoc.go:209; no helper trusts kccs/x5chain; doc.go:28-38); key type per method/suite; X.509 CRED bstr(DER), CCS untagged with cnf; compact kid rule; MAC ≥ 8 bytes; SUITES_I downgrade check (message1.go:62-79); duplicates not processed twice and messages not regenerated (state machine; coap responder take/release, coap/responder.go:264-283); state kept only for HandshakeTimeout; §8 MTI: kid, Exporter, ERR_CODE 1/2, EAD, suites 2 and 3; AEAD only, tag ≥ 64 bits, hash ≥ 256 bits; fresh ephemeral per handshake from crypto/rand; X25519 low-order rejection (stdlib) before any custom DHKey; P-256/P-384 point validation for G_X/G_Y and COSE_Key; constant-time MAC compare (handshake.go:250-252); shared secrets, K/IV and keystream erased (handshake.go:173-194,262,267; message2.go:90,136); abort on CDDL violations, wrong lengths, non-deterministic CBOR; x5chain format (one cert bstr, array ≥ 2, end-entity first) and no trust-anchor update; certificate key checked against the algorithm (NewX509, edhoc.go:286-313); COSE_Key kty/crv/x/y consistency.

Findings:
- D-1 (low–medium, §9.8 MUST delete ephemeral keys after key derivation): G_Y on the Responder (methods 0/1) and G_X on the Initiator, and PRK_2e, are kept after their last use — until WriteMessage3/finish (handshake.go:46-54,317), i.e. up to HandshakeTimeout per pending handshake in coap. ecdh.PrivateKey cannot be zeroed (doc.go:24-26), only dropped. Fix: drop h.eph at the end of Initiator.readMessage2 and on the Responder after writeMessage2 when the Initiator signs; clear prk2e once PRK_3e2m and KEYSTREAM_2 are done; extend TestKeysErased.
- D-2 (low–medium, RFC 9052 §7.1; RFC 9528 §9.2 advice): COSE_Key alg (3) and key_ops (4) in a CCS are ignored (credential.go:476-477); a P-256 key declared for ECDH-ES is accepted for ES256 (signaturePublicKey, edhoc.go:298-313) and vice versa. Fix: parse alg/key_ops and reject a key whose declared use does not match (signature alg when the peer signs, ECDH when it uses static DH). Fixed in #937: the own credential (when the Config is validated) and the peer credential (when PeerCredential returns it) are checked against the role the method gives that side. Only alg, key_ops and crv are read, not the key material. A signature key needs key_ops sign or verify, and verify for the peer's key (RFC 9053 §2.1); its alg must not be an ECDH alg or a signature alg that no EDHOC cipher suite can use, such as an RSA or post-quantum one, and must match the curve (ES256/ESP256 P-256, ES384/ESP384 P-384, ES512/ESP512 P-521, ES256K secp256k1, EdDSA Ed25519/Ed448, Ed25519, Ed448). A static DH key may have empty key_ops (RFC 9053 §6.3.1 for a public key, although the RFC 9052 CDDL asks for at least one element) or derive key/derive bits; its alg must not be a registered signature alg, RSA and post-quantum ones included. ECDH algs bind no curve. Unknown algs, such as text or integers outside int64, are ignored. A CBOR map is always taken for a claims set; it need not be deterministically encoded, but one that is not well-formed, is followed by other bytes, repeats a key that leads to alg, crv or key_ops, or has a COSE_Key that is not a map is rejected. Keys without alg and key_ops, and X.509 credentials, are accepted as before.
- D-3 (low, RFC 9360 §2 / RFC 9528 §9.3): X5T always uses SHA-256/64 (credential.go:61-69), also for suite 24; no parser/matcher for a received x5t with alg -16/-43. Fix: X5T with an alg parameter and an IDCred.X5T() accessor.
- D-4 (low, MAY, §3.7): a CCS with a compressed EC2 key (y = bool) is rejected (credential.go:474-475,514). Fix: accept bool y and decompress, keeping CRED_x as received.
- D-5 (low, robustness): a typed-nil key returned by PeerCredential panics in dhPublicKey/signaturePublicKey (edhoc.go:286-313; k.Curve() on a nil *ecdh.PublicKey). Fix: nil checks, as clonePublicKey already does. Fixed in #862: lookupPeer copies the key with clonePublicKey and fails the handshake on a nil, zero-value or malformed key.
- D-6 (low, §9.7 SHOULD): DoS mitigation is bounded (MaxHandshakes, HandshakeTimeout) and documented, but there is no built-in Echo / address check before the Responder spends a key generation and ECDH per message_1. Fix: optional RequireEcho or a pre-ReadMessage1 hook in ResponderConfig.
- (same as A-1) one credential per ID_CRED lookup, §3.5.3.

## RFC 9528 Appendix A, RFC 9668 and RFC 8613 identifiers

OK: OSCORE Master Secret/Salt from the Exporter (labels 0/1, empty context, AEAD key length / 8 bytes), application AEAD and hash of the suite, Sender/Recipient ID mapping per Table 14 (net/edhoc/session.go:14-140; net/edhoc/coap/coap.go:48-84), context added only after a successful message_3 (coap/responder.go:310-325); CoAP transport: POST /.well-known/edhoc answered 2.04, C_x prepended, `true` before message_1, Content-Format 65 for requests and 64 for responses, the same on TCP (coap/initiator.go:109-172; coap/responder.go:138-226); EDHOC error messages in 4.00/5.00 with application/edhoc+cbor-seq (coap/responder.go:157-312, udp/client/oscore.go:776, tcp/client/conn.go:787); EDHOC option 21, at most once (4.02 on repeat), value ignored (message/option.go:91; net/oscore/message.go:41-43,205); combined request steps 2–8 (coap/responder.go:355-374), unprotected EDHOC error response when message_3 fails, normal RFC 8613 handling when OSCORE fails after EDHOC; Outer Block-wise reassembly before EDHOC processing over UDP; C_R not in use, not C_I, not an existing Recipient ID (coap/responder.go:196-222); profiles with message_4 refuse combined requests; ID length ≤ nonce length − 6 and (Recipient ID, ID Context) uniqueness (net/oscore/context.go:382, processor.go:399-403).

Not implemented (N/A): reverse message flow (A.2.2), 4.01 + Echo (MAY), web linking (RFC 9668 §6).

Findings:
- C-1 (low–medium, RFC 9668 §3.3.1 step 1 MUST 4.00): with a hook, an EDHOC option without OSCORE gets no response under PlaintextDisabled when OSCORE error responses are off, and none for a NON request over UDP (pinned by udp/oscore_edhoc_test.go:181,185-186). Fix: always answer ErrEDHOCWithoutOSCORE with 4.00 (NON 4.00 for NON), or document the deviation. Fixed in #824: the transports always answer ErrEDHOCWithoutOSCORE with 4.00, and with a NON 4.00 for a NON request.
- C-2 (low–medium, RFC 9528 §5.3.3/§5.5.3, RFC 9668 §4.1.3 MUST): Initiate never sends an EDHOC error message (documented, coap/initiator.go:58-61), also not when C_R == C_I (the abort happens, message2.go:168-170). Fix: best-effort POST of C_R || error message (Content-Format 65) when message_2/message_4 processing fails and C_R is known.
- C-3 (low, §3.3.1 / RFC 9668 §4.1.1, A.2.3): the peer's connection ID is checked against the OSCORE ID length only in Session.OSCORE (session.go:119), after the whole handshake, and fails as 5.00 instead of a 4.00 client error; on the Initiator only after message_3 was sent. C_I is not checked against other in-progress Initiate calls or pending Responder C_Rs (collision is caught later by addLocked). Fix: reject an over-long C_I right after message_1 with 4.00/ERR_CODE 1 and check C_R before sending message_3.
- C-4 (low, RFC 9668 §3.3.1 step 4): with Message4 set, a combined request gets 4.00 but the pending EDHOC session is not aborted (coap/responder.go:351-353). Fix: take/release the session for that C_R, or document.
- C-5 (low, RFC 9668 §3.3.1 "error code 1"): a failing combined request can carry ERR_CODE 3 or an application error code (coap/responder.go:385 via errorMessage). Fix: use ERR_CODE 1 there, or document that §6 codes are allowed. Fixed: the hook answers every failure with an unprotected EDHOC error message with ERR_CODE 1 (oscore.WithErrorResponse), except a message_3 that is itself an error message, and a processed message_3 whose OSCORE context cannot be added, which gets a 5.00 without a payload, as in B-5.

