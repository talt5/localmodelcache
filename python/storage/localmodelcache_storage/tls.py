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

"""
Check certificates as Python did before 3.13.

Since 3.13, Python and urllib3 refuse a certificate that breaks a formal rule of RFC 5280, such as
one without an authority key identifier. Many private CAs issue those, so downloads from their
servers would fail. The CA, the name and the dates of a certificate are checked as before.

Import this module before the clients: aiohttp creates its TLS context when it is imported.
"""

import ssl

import urllib3.util.ssl_

_create_default_context = ssl.create_default_context


def _create_context(*args, **kwargs) -> ssl.SSLContext:
    context = _create_default_context(*args, **kwargs)
    context.verify_flags &= ~ssl.VERIFY_X509_STRICT
    return context


ssl.create_default_context = _create_context
ssl._create_default_https_context = _create_context
urllib3.util.ssl_.VERIFY_X509_STRICT = ssl.VerifyFlags(0)
