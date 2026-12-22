# Copyright 2026 The LocalModelCache Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import datetime
import http.server
import json
import os
import ssl
import subprocess
import sys
import threading

import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID

_NOW = datetime.datetime.now(datetime.timezone.utc)
_DAY = datetime.timedelta(days=1)

# Runs in its own process, as in a download Pod: aiohttp reads its CAs when it is imported.
_GET_WITH_EACH_CLIENT = """
import asyncio, json, sys
import localmodelcache_storage
import aiohttp, requests
from urllib.request import urlopen

async def get(url):
    async with aiohttp.ClientSession() as session, session.get(url):
        pass

errors = {}
for name, client in {
    "requests": requests.get,
    "urllib": urlopen,
    "aiohttp": lambda url: asyncio.run(get(url)),
}.items():
    try:
        client(sys.argv[1])
        errors[name] = ""
    except Exception as e:
        errors[name] = str(e)
print(json.dumps(errors))
"""


class _Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(204)
        self.end_headers()

    def log_message(self, *_):
        pass


def _certificate(name, key, issuer, issuer_key, not_after=_NOW + _DAY):
    """A certificate without key identifiers, which RFC 5280 asks for."""
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
    builder = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(issuer or subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(_NOW - 2 * _DAY)
        .not_valid_after(not_after)
    )
    if issuer:
        names = x509.SubjectAlternativeName([x509.DNSName(name)])
        builder = builder.add_extension(names, critical=False)
    else:
        # RFC 5280 also asks for this extension to be critical.
        ca = x509.BasicConstraints(ca=True, path_length=None)
        builder = builder.add_extension(ca, critical=False)
    return builder.sign(issuer_key, hashes.SHA256())


@pytest.fixture
def get_errors(tmp_path):
    """Starts a server and returns the error that each client gets from it."""
    servers = []

    def run(name="localhost", not_after=_NOW + _DAY, trusted=True):
        ca_key, key = (ec.generate_private_key(ec.SECP256R1()) for _ in range(2))
        ca = _certificate("private CA", ca_key, None, ca_key)
        certificate = _certificate(name, key, ca.subject, ca_key, not_after)
        pem = serialization.Encoding.PEM
        chain = tmp_path / "server.pem"
        chain.write_bytes(
            key.private_bytes(
                pem,
                serialization.PrivateFormat.PKCS8,
                serialization.NoEncryption(),
            )
            + certificate.public_bytes(pem)
        )
        if not trusted:
            other_key = ec.generate_private_key(ec.SECP256R1())
            ca = _certificate("private CA", other_key, None, other_key)
        ca_bundle = tmp_path / "cabundle.crt"
        ca_bundle.write_bytes(ca.public_bytes(pem))

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        servers.append(server)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(chain)
        server.socket = context.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()

        output = subprocess.run(
            [
                sys.executable,
                "-c",
                _GET_WITH_EACH_CLIENT,
                f"https://localhost:{server.server_port}/",
            ],
            env={
                **os.environ,
                "REQUESTS_CA_BUNDLE": str(ca_bundle),
                "SSL_CERT_FILE": str(ca_bundle),
            },
            check=True,
            capture_output=True,
            timeout=60,
        )
        return json.loads(output.stdout)

    yield run
    for server in servers:
        server.shutdown()
        server.server_close()


def test_certificate_of_a_private_ca_without_key_identifiers(get_errors):
    assert get_errors() == {"requests": "", "urllib": "", "aiohttp": ""}


@pytest.mark.parametrize(
    "certificate",
    [
        {"trusted": False},
        {"name": "other.example"},
        {"not_after": _NOW - _DAY},
    ],
    ids=["unknown CA", "other name", "expired"],
)
def test_certificate_that_is_not_valid(get_errors, certificate):
    errors = get_errors(**certificate)

    assert len(errors) == 3
    for error in errors.values():
        assert "CERTIFICATE_VERIFY_FAILED" in error
