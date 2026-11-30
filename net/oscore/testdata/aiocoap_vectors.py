# Generates aiocoap_vectors.json with aiocoap 0.4.17:
#
#   pip install 'aiocoap[oscore]==0.4.17'
#   python aiocoap_vectors.py > aiocoap_vectors.json
#
# Each case uses the inputs of RFC 8613 Appendix C.1, C.4, C.7 and C.8 with
# a different AEAD algorithm and HKDF hash. One more case per algorithm uses a
# client Sender ID of the algorithm's maximum length, an ID Context and a
# 5-byte Partial IV, filling every byte of the request nonce.

import json
from importlib.metadata import version

import aiocoap
from aiocoap import oscore
from aiocoap.numbers.codes import Code

MASTER_SECRET = bytes.fromhex("0102030405060708090a0b0c0d0e0f10")
MASTER_SALT = bytes.fromhex("9e7ca92223786340")
CLIENT_ID = b""
SERVER_ID = bytes.fromhex("01")
ID_CONTEXT = bytes.fromhex("37cbf3210017a2d3")
REQUEST_SEQUENCE = 20
LONG_REQUEST_SEQUENCE = 0xA1B2C3D4E5

ALGORITHMS = [
    ("A128GCM", 1),
    ("A192GCM", 2),
    ("A256GCM", 3),
    ("AES-CCM-16-64-128", 10),
    ("AES-CCM-16-64-256", 11),
    ("AES-CCM-64-64-128", 12),
    ("AES-CCM-64-64-256", 13),
    ("ChaCha20/Poly1305", 24),
    ("AES-CCM-16-128-128", 30),
    ("AES-CCM-16-128-256", 31),
    ("AES-CCM-64-128-128", 32),
    ("AES-CCM-64-128-256", 33),
]
HASHES = ["sha256", "sha384", "sha512"]


class Context(oscore.CanProtect, oscore.CanUnprotect, oscore.SecurityContextUtils):
    def __init__(self, algorithm, hashfun, sender_id, recipient_id, id_context, sequence):
        self.alg_aead = oscore.algorithms[algorithm]
        self.hashfun = oscore.hashfunctions[hashfun]
        self.id_context = id_context
        self.sender_id = sender_id
        self.recipient_id = recipient_id
        self.sender_sequence_number = sequence
        self.recipient_replay_window = oscore.ReplayWindow(32, lambda: None)
        self.recipient_replay_window.initialize_empty()
        self.derive_keys(MASTER_SALT, MASTER_SECRET)

    def post_seqnoincrease(self):
        pass


def option(message):
    return message.opt.oscore.hex()


def request():
    return aiocoap.Message(
        code=Code.GET,
        uri_host="localhost",
        uri_path=["tv1"],
    )


def response():
    return aiocoap.Message(
        code=Code.CONTENT,
        payload=b"Hello World!",
    )


def protect_response(server, protected_request, reuse_nonce):
    # Each response needs its own unprotect, since protect consumes the
    # request's nonce-reuse permission.
    server.recipient_replay_window.initialize_empty()
    _, request_id = server.unprotect(incoming(protected_request))
    request_id.can_reuse_nonce = reuse_nonce
    protected, _ = server.protect(response(), request_id)
    return protected


def incoming(message):
    # Type and Message ID are not part of the OSCORE AAD; encode needs them.
    message.mtype, message.mid = aiocoap.CON, 0
    copy = aiocoap.Message.decode(message.encode())
    copy.direction = aiocoap.message.Direction.INCOMING
    return copy


def long_ids(algorithm):
    size = oscore.algorithms[algorithm].iv_bytes - 6
    return bytes(range(0xA1, 0xA1 + size)), b""


def case(name, value, hashfun, client_id=CLIENT_ID, server_id=SERVER_ID, id_context=None, sequence=REQUEST_SEQUENCE):
    client = Context(name, hashfun, client_id, server_id, id_context, sequence)
    server = Context(name, hashfun, server_id, client_id, id_context, 0)
    protected_request, _ = client.protect(request())
    response_reused = protect_response(server, protected_request, True)
    response_piv = protect_response(server, protected_request, False)
    return {
        "algorithm": value,
        "hkdf": hashfun,
        "requestSequence": sequence,
        "clientId": client_id.hex(),
        "serverId": server_id.hex(),
        "idContext": None if id_context is None else id_context.hex(),
        "clientSenderKey": client.sender_key.hex(),
        "clientRecipientKey": client.recipient_key.hex(),
        "commonIv": client.common_iv.hex(),
        "requestOption": option(protected_request),
        "requestCiphertext": protected_request.payload.hex(),
        "responseOption": option(response_reused),
        "responseCiphertext": response_reused.payload.hex(),
        "responsePivOption": option(response_piv),
        "responsePivCiphertext": response_piv.payload.hex(),
    }


print(
    json.dumps(
        {
            "generator": "aiocoap " + version("aiocoap"),
            "cases": [case(n, v, h) for n, v in ALGORITHMS for h in HASHES]
            + [case(n, v, "sha256", *long_ids(n), ID_CONTEXT, LONG_REQUEST_SEQUENCE) for n, v in ALGORITHMS],
        },
        indent=2,
    )
)
