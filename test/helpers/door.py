#!/usr/bin/env python3
"""door.py <socket> <Cedana Cloud's URL>: a node's door (config `door`) for tests of a daemon with no
spoke. It passes what comes to the socket on to Cedana Cloud, with the credential in the environment's
CLOUD_CREDENTIAL, as a node's helper passes it to the spoke with its own."""
import http.server
import os
import shutil
import socketserver
import sys
import urllib.error
import urllib.request

path, cloud = sys.argv[1:3]
credential = os.environ["CLOUD_CREDENTIAL"]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_):  # the caller follows it: a file is fetched from where it is
        return None


opener = urllib.request.build_opener(NoRedirect)


class Door(http.server.BaseHTTPRequestHandler):
    def forward(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)) or None
        headers = {k: v for k, v in self.headers.items() if k.lower() in ("content-type", "content-encoding")}
        request = urllib.request.Request(
            cloud + self.path, body, headers | {"Authorization": "Bearer " + credential}, method=self.command
        )
        try:
            answer = opener.open(request, timeout=300)
        except urllib.error.HTTPError as other:  # a redirect too
            answer = other
        except OSError as error:
            return self.send_error(502, str(error))
        with answer:
            self.send_response(answer.status)
            for name in ("Content-Type", "Content-Length", "Location", "Retry-After"):
                if answer.headers.get(name):
                    self.send_header(name, answer.headers[name])
            self.end_headers()
            shutil.copyfileobj(answer, self.wfile)

    do_GET = do_POST = forward

    def log_message(self, *_):
        pass

    def address_string(self):
        return "door"


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


if os.path.exists(path):
    os.unlink(path)
os.umask(0o177)
Server(path, Door).serve_forever()
