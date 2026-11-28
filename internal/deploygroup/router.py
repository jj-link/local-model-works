#!/usr/bin/env python3
"""OpenAI-compatible router for the members of an LMW deployment group.

Each conversation goes to the same server so its prompt cache is reused.
A conversation is identified by the X-Conversation-Id header, else the
request's "user" field, else the messages up to and including the first user
message (they stay identical on every later turn). A new conversation goes to
the server with the fewest requests in flight, and the router remembers that
choice for its later turns. When a conversation's server is at capacity and
another has a free stream, that one request goes to the other server:
reprocessing a prompt there is faster than queueing.
"""
import argparse
import hashlib
import http.client
import json
import socket
import sys
import threading
import time
from collections import OrderedDict
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HOP_HEADERS = {'connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization',
               'te', 'trailers', 'transfer-encoding', 'upgrade', 'content-length', 'host'}
# A peer that vanishes (a member losing power, a client whose network drops)
# never closes its connection. Without these limits a streaming request would
# wait out the whole timeout, or TCP's ~15-minute retransmission give-up, and
# keep its slot counted. Keepalive probes catch an idle dead peer;
# TCP_USER_TIMEOUT catches one that stops acknowledging data we sent it.
KEEPALIVE_IDLE, KEEPALIVE_INTERVAL, KEEPALIVE_COUNT = 30, 10, 3
UNACKED_TIMEOUT_MS = 60000


def detect_dead_peer(sock):
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
    if hasattr(socket, 'TCP_KEEPIDLE'):
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPIDLE, KEEPALIVE_IDLE)
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPINTVL, KEEPALIVE_INTERVAL)
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPCNT, KEEPALIVE_COUNT)
    if hasattr(socket, 'TCP_USER_TIMEOUT'):
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_USER_TIMEOUT, UNACKED_TIMEOUT_MS)


class KeepAliveConnection(http.client.HTTPConnection):
    def connect(self):
        super().connect()
        detect_dead_peer(self.sock)


class Backend:
    def __init__(self, url):
        parsed = urllib.parse.urlsplit(url)
        self.url = url
        self.host = parsed.hostname
        self.port = parsed.port or 80
        self.in_flight = 0
        self.healthy = True
        self.health = None

    def connection(self, timeout):
        return KeepAliveConnection(self.host, self.port, timeout=timeout)


class Router:
    # Remembered conversations: enough for many days of chats, bounded memory.
    MAX_REMEMBERED = 100000

    def __init__(self, backends, capacity):
        self.backends = backends
        self.capacity = capacity
        self.lock = threading.Lock()
        self.assigned = OrderedDict()  # conversation key -> Backend, least recently used first

    def ranked(self, key):
        """Backends in rendezvous order for key, healthy ones first."""
        def weight(backend):
            return hashlib.sha256((backend.url + '\0' + key).encode()).digest()
        order = sorted(self.backends, key=weight, reverse=True)
        return [b for b in order if b.healthy] + [b for b in order if not b.healthy]

    def acquire(self, key):
        """Pick a backend and count the request against it; returns (backend, reason, order)."""
        with self.lock:
            order = self.ranked(key)
            home = self.assigned.get(key)
            if home is not None and home.healthy:
                self.assigned.move_to_end(key)
                choice, reason = home, 'affinity'
                if home.in_flight >= self.capacity:
                    free = [b for b in order if b is not home and b.healthy and b.in_flight < self.capacity]
                    if free:
                        choice, reason = min(free, key=lambda b: b.in_flight), 'overflow'
            else:
                # New conversation, or its server is down: the least busy healthy server
                # (ties broken by the stable hash order) becomes its home.
                candidates = [b for b in order if b.healthy] or order
                choice = min(candidates, key=lambda b: b.in_flight)
                reason = 'new' if home is None else 'rehome'
                self.assigned[key] = choice
                self.assigned.move_to_end(key)
                while len(self.assigned) > self.MAX_REMEMBERED:
                    self.assigned.popitem(last=False)
            choice.in_flight += 1
            return choice, reason, order

    def move(self, current, target):
        with self.lock:
            current.in_flight -= 1
            target.in_flight += 1

    def release(self, backend):
        with self.lock:
            backend.in_flight -= 1


def conversation_key(headers, body):
    explicit = headers.get('X-Conversation-Id')
    if explicit:
        return 'id:' + explicit
    if isinstance(body, dict):
        if isinstance(body.get('user'), str) and body['user']:
            return 'user:' + body['user']
        messages = body.get('messages')
        if isinstance(messages, list) and messages:
            prefix = []
            for message in messages:
                prefix.append(message)
                if isinstance(message, dict) and message.get('role') == 'user':
                    break
            return 'msg:' + hashlib.sha256(json.dumps(prefix, sort_keys=True).encode()).hexdigest()
        if 'prompt' in body:
            return 'prompt:' + hashlib.sha256(json.dumps(body['prompt'], sort_keys=True).encode()).hexdigest()
    return 'body:' + hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest()


def health_loop(router, interval):
    while True:
        for backend in router.backends:
            ok = False
            body = None
            try:
                conn = backend.connection(5)
                conn.request('GET', '/health')
                response = conn.getresponse()
                raw = response.read()
                ok = response.status == 200
                conn.close()
                if ok:
                    try:
                        body = json.loads(raw)
                    except ValueError:
                        body = None
            except OSError:
                ok = False
            if ok != backend.healthy:
                log('backend %s %s' % (backend.url, 'healthy' if ok else 'UNHEALTHY'))
            backend.healthy = ok
            backend.health = body if isinstance(body, dict) else None
        time.sleep(interval)


def combined_health(backends):
    """The first healthy backend's /health body, with live counters and
    batch size summed over every healthy backend, so a client of the router
    sees the whole group as one TensorFold server."""
    healthy = [b for b in backends if b.healthy]
    bodies = [b.health for b in healthy if isinstance(b.health, dict)]
    out = dict(bodies[0]) if bodies else {}
    if bodies:
        live = {}
        for body in bodies:
            for key, value in (body.get('live') or {}).items():
                if isinstance(value, (int, float)) and not isinstance(value, bool):
                    live[key] = live.get(key, 0) + value
        if live:
            out['live'] = live
        sizes = [b.get('max_batch_size') for b in bodies]
        if all(isinstance(s, int) for s in sizes):
            out['max_batch_size'] = sum(sizes)
    out['status'] = 'ok' if healthy else 'unavailable'
    out['healthy_backends'] = [b.url for b in healthy]
    return out


def log(message):
    print(time.strftime('%Y-%m-%dT%H:%M:%S ') + message, file=sys.stderr, flush=True)


def make_handler(router, timeout):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = 'HTTP/1.1'

        def log_message(self, *_):
            pass

        def setup(self):
            super().setup()
            detect_dead_peer(self.connection)

        def do_GET(self):
            if self.path == '/router/status':
                with router.lock:
                    status = [{'backend': b.url, 'healthy': b.healthy, 'in_flight': b.in_flight}
                              for b in router.backends]
                self.send_json(200, {'capacity_per_backend': router.capacity, 'backends': status})
                return
            if self.path == '/health':
                body = combined_health(router.backends)
                self.send_json(200 if body['healthy_backends'] else 503, body)
                return
            if self.path == '/metrics':
                self.send_metrics()
                return
            # /v1/models and other reads: first healthy backend.
            self.forward(router.ranked('read'), 'read', None, 'read')

        def do_POST(self):
            length = int(self.headers.get('Content-Length') or 0)
            raw = self.rfile.read(length) if length else b''
            try:
                body = json.loads(raw) if raw else {}
            except ValueError:
                body = None
            key = conversation_key(self.headers, body)
            backend, reason, order = router.acquire(key)
            try:
                self.forward([backend] + [b for b in order if b is not backend], key, raw, reason, counted=backend)
            finally:
                # forward() moves the count when it fails over; release whatever is held.
                router.release(self.counted)

        def forward(self, candidates, key, raw, reason, counted=None):
            self.counted = counted
            last_error = None
            for index, backend in enumerate(candidates):
                if index and not backend.healthy:
                    continue
                if counted is not None and backend is not self.counted:
                    router.move(self.counted, backend)
                    self.counted = backend
                    reason = 'failover'
                headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_HEADERS}
                try:
                    conn = backend.connection(timeout)
                    conn.request(self.command, self.path, body=raw, headers=headers)
                    response = conn.getresponse()
                except OSError as exc:
                    last_error = exc
                    backend.healthy = False
                    log('backend %s failed before response: %s' % (backend.url, exc))
                    continue
                log('%s %s -> %s (%s, key %s)' % (self.command, self.path, backend.url, reason, key[:24]))
                try:
                    self.relay(response, backend)
                finally:
                    # Closing stops the member generating for a client that is gone.
                    conn.close()
                return
            self.send_json(502, {'error': {'message': 'no backend reachable: %s' % last_error}})

        def relay(self, response, backend):
            self.send_response(response.status)
            for name, value in response.getheaders():
                if name.lower() not in HOP_HEADERS:
                    self.send_header(name, value)
            self.send_header('X-Routed-To', backend.url)
            self.send_header('Transfer-Encoding', 'chunked')
            self.end_headers()
            try:
                while True:
                    chunk = response.read1(65536)
                    if not chunk:
                        break
                    self.wfile.write(b'%x\r\n%s\r\n' % (len(chunk), chunk))
                    self.wfile.flush()
                self.wfile.write(b'0\r\n\r\n')
                self.wfile.flush()
            except (OSError, http.client.HTTPException) as exc:
                log('stream from %s ended early: %s' % (backend.url, exc))
                self.close_connection = True

        def send_metrics(self):
            lines = []
            metadata = set()
            for backend in router.backends:
                label = 'lmw_backend=' + json.dumps(backend.url)
                conn = backend.connection(min(timeout, 5))
                try:
                    conn.request('GET', '/metrics')
                    response = conn.getresponse()
                    if response.status != 200:
                        raise OSError('metrics returned HTTP %d' % response.status)
                    body = response.read().decode()
                except (OSError, http.client.HTTPException, UnicodeError) as exc:
                    log('metrics from %s unavailable: %s' % (backend.url, exc))
                    lines.append('lmw_backend_up{%s} 0' % label)
                    continue
                finally:
                    conn.close()
                lines.append('lmw_backend_up{%s} 1' % label)
                for line in body.splitlines():
                    if not line.strip():
                        continue
                    if line.startswith('#'):
                        if line not in metadata:
                            metadata.add(line)
                            lines.append(line)
                        continue
                    end = line.rfind('}')
                    if end >= 0:
                        separator = '' if line[end - 1] == '{' else ','
                        lines.append(line[:end] + separator + label + line[end:])
                    else:
                        name, value = line.split(None, 1)
                        lines.append(name + '{' + label + '} ' + value)
            data = ('\n'.join(lines) + '\n').encode()
            self.send_response(200)
            self.send_header('Content-Type', 'text/plain; version=0.0.4; charset=utf-8')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def send_json(self, status, document):
            data = json.dumps(document).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    return Handler


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--listen', default='0.0.0.0:8890')
    parser.add_argument('--backend', action='append', required=True, help='http://host:port, repeat per server')
    parser.add_argument('--capacity', type=int, default=4, help='concurrent streams per server')
    parser.add_argument('--timeout', type=float, default=3600)
    parser.add_argument('--health-interval', type=float, default=5)
    args = parser.parse_args()
    router = Router([Backend(url) for url in args.backend], args.capacity)
    threading.Thread(target=health_loop, args=(router, args.health_interval), daemon=True).start()
    host, port = args.listen.rsplit(':', 1)
    # socketserver's default backlog is 5: a burst of simultaneous chats overflowed
    # it and one client saw "connection reset by peer".
    ThreadingHTTPServer.request_queue_size = 1024
    server = ThreadingHTTPServer((host, int(port)), make_handler(router, args.timeout))
    server.daemon_threads = True
    log('routing %s across %s (capacity %d each)' % (args.listen, ', '.join(args.backend), args.capacity))
    server.serve_forever()


if __name__ == '__main__':
    main()
