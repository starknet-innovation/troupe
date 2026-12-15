"""issuer HOST

Who issued the certificate HOST presents to this VM on port 443: prints
{"status": "passed", "organization": ...}. A creation on microsandbox asks it about a host no
key is for: there the answer must be the host's real issuer, never the VM runtime's own
certificate authority (which would mean every host's TLS is being inspected).
"""
import json
import re
import socket
import ssl
import sys


def organization(host, connect=socket.create_connection, context=None):
    with connect((host, 443), timeout=20) as raw:
        with (context or ssl.create_default_context()).wrap_socket(raw, server_hostname=host) as tls:
            issuer = dict(pair[0] for pair in tls.getpeercert()["issuer"])
    return issuer.get("organizationName", "")


def main(argv):
    if len(argv) != 1 or not re.fullmatch(r"[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?", argv[0]):
        print("usage: issuer HOST", file=sys.stderr)
        return 2
    try:
        found = organization(argv[0])
    except (OSError, ssl.SSLError, KeyError, ValueError):
        print(json.dumps({"status": "failed", "class": "host_unreachable"}))
        return 1
    print(json.dumps({"status": "passed", "organization": found[:200]}))
    return 0
