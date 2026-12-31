#!/usr/bin/env python3
"""Isolated relay test harness for the conformance suite.

Everything runs on loopback with fresh temporary LMDB databases, fresh config
files, and dynamic ports. No production relay, config, or database is touched.
"""

from __future__ import annotations

import hashlib
import http.client
import json
import os
import random
import re
import socket
import struct
import subprocess
import tempfile
import time
from pathlib import Path

import coincurve
import lmdb
import websocket

IO_TIMEOUT = 8.0


class TestFailure(Exception):
    pass


def require(condition, message):
    if not condition:
        raise TestFailure(message)


def compact(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False)


def event_ids(events):
    return [ev["id"] for ev in events]


def format_ids(ids):
    return "[" + ", ".join(ids) + "]"


class EventFactory:
    def __init__(self, seed):
        self.seed = seed
        self.counter = 0
        self.keys = {}
        self.random = random.Random(seed)

    def key(self, name):
        if name in self.keys:
            return self.keys[name]
        attempt = 0
        while True:
            material = f"relay-conformance:{self.seed}:key:{name}:{attempt}".encode()
            secret = hashlib.sha256(material).digest()
            try:
                private = coincurve.PrivateKey(secret)
                break
            except Exception:
                attempt += 1
        public = private.public_key.format(compressed=True)[1:].hex()
        self.keys[name] = (private, public)
        return self.keys[name]

    def event(
        self,
        key_name,
        kind,
        created_at=None,
        tags=None,
        content=None,
        label=None,
        expiration=None,
        protected=False,
    ):
        private, public = self.key(key_name)
        self.counter += 1
        nonce = self.random.getrandbits(64)
        if created_at is None:
            created_at = int(time.time())
        event_tags = [list(t) for t in (tags or [])]
        if label is not None:
            event_tags.append(["t", label])
        if expiration is not None:
            event_tags.append(["expiration", str(int(expiration))])
        if protected:
            event_tags.append(["-"])
        ev = {
            "kind": int(kind),
            "created_at": int(created_at),
            "tags": event_tags,
            "content": content if content is not None
            else f"relay-conformance {label or 'event'} n={self.counter} nonce={nonce:016x}",
            "pubkey": public,
        }
        serialized = compact(
            [0, ev["pubkey"], ev["created_at"], ev["kind"], ev["tags"], ev["content"]]
        ).encode()
        ev["id"] = hashlib.sha256(serialized).hexdigest()
        ev["sig"] = private.sign_schnorr(bytes.fromhex(ev["id"])).hex()
        return ev


def message_summary(msg):
    if not isinstance(msg, list) or not msg:
        return repr(msg)
    if msg[0] == "EVENT" and len(msg) >= 3 and isinstance(msg[2], dict):
        ev = msg[2]
        return (
            f"EVENT sub={msg[1]} id={ev.get('id')} kind={ev.get('kind')} "
            f"created_at={ev.get('created_at')}"
        )
    return compact(msg)[:1000]


class WSClient:
    def __init__(self, url, label, timeout=IO_TIMEOUT, real_ip=None):
        self.url = url
        self.label = label
        self.trace = []
        headers = [f"X-Real-IP: {real_ip or '127.0.0.1'}"]
        try:
            self.ws = websocket.create_connection(
                url,
                timeout=timeout,
                suppress_origin=True,
                http_proxy_host=None,
                http_proxy_port=None,
                header=headers,
            )
        except Exception as exc:
            raise TestFailure(f"{label}: WebSocket connect to {url} failed: {exc}") from exc

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        self.close()

    def close(self):
        try:
            self.ws.close()
        except Exception:
            pass

    def _trace(self, direction, text):
        self.trace.append((direction, text))
        if len(self.trace) > 100:
            del self.trace[:-100]

    def traceback_text(self):
        return "recent WebSocket messages:\n" + "\n".join(
            f"  {direction} {text}" for direction, text in self.trace[-20:]
        )

    def send(self, msg):
        self._trace("send", message_summary(msg))
        try:
            self.ws.send(compact(msg))
        except Exception as exc:
            raise TestFailure(f"{self.label}: WebSocket send failed: {exc}") from exc

    def send_raw(self, text):
        self._trace("send_raw", str(text)[:300])
        try:
            self.ws.send(text)
        except Exception as exc:
            raise TestFailure(f"{self.label}: WebSocket raw send failed: {exc}") from exc

    def recv(self, timeout=IO_TIMEOUT):
        try:
            self.ws.settimeout(max(0.001, timeout))
            raw = self.ws.recv()
        except websocket.WebSocketTimeoutException:
            return None
        except Exception as exc:
            raise TestFailure(
                f"{self.label}: WebSocket receive failed: {exc}\n{self.traceback_text()}"
            ) from exc
        if raw == "":
            raise TestFailure(f"{self.label}: WebSocket EOF\n{self.traceback_text()}")
        try:
            if isinstance(raw, bytes):
                raw = raw.decode("utf-8")
            msg = json.loads(raw)
        except Exception as exc:
            raise TestFailure(f"{self.label}: invalid relay JSON {raw!r}: {exc}") from exc
        self._trace("recv", message_summary(msg))
        return msg

    def recv_non_auth(self, timeout=IO_TIMEOUT):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            msg = self.recv(remaining)
            if msg is None:
                return None
            if isinstance(msg, list) and msg and msg[0] == "AUTH":
                continue
            return msg

    def wait_for(self, predicate, description, timeout=IO_TIMEOUT, ignore_auth=True):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TestFailure(
                    f"{self.label}: timeout waiting for {description}\n{self.traceback_text()}"
                )
            msg = self.recv(remaining)
            if msg is None:
                continue
            if ignore_auth and isinstance(msg, list) and msg and msg[0] == "AUTH":
                continue
            if predicate(msg):
                return msg

    def request(self, filters, sub_id="q", timeout=IO_TIMEOUT):
        if isinstance(filters, dict):
            filters = [filters]
        self.send(["REQ", sub_id] + list(filters))
        events = []
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TestFailure(
                    f"{self.label}: timeout waiting for EOSE sub={sub_id}; "
                    f"received={format_ids(event_ids(events))}\n{self.traceback_text()}"
                )
            msg = self.recv(remaining)
            if msg is None or not isinstance(msg, list) or not msg:
                continue
            if msg[0] == "AUTH":
                continue
            if msg[0] == "EVENT" and len(msg) >= 3 and msg[1] == sub_id:
                require(isinstance(msg[2], dict), f"{self.label}: malformed EVENT: {msg!r}")
                events.append(msg[2])
            elif msg[0] == "EOSE" and len(msg) >= 2 and msg[1] == sub_id:
                return events
            elif msg[0] == "CLOSED" and len(msg) >= 3 and msg[1] == sub_id:
                raise TestFailure(f"{self.label}: subscription {sub_id} closed: {msg[2]}")
            elif msg[0] == "NOTICE":
                raise TestFailure(f"{self.label}: NOTICE during REQ {sub_id}: {msg[1:]}")

    def count(self, filters, sub_id="count", timeout=IO_TIMEOUT):
        if isinstance(filters, dict):
            filters = [filters]
        self.send(["COUNT", sub_id] + list(filters))

        def is_count(msg):
            return (
                isinstance(msg, list)
                and len(msg) >= 3
                and msg[0] == "COUNT"
                and msg[1] == sub_id
            )

        msg = self.wait_for(is_count, f"COUNT sub={sub_id}", timeout)
        require(
            isinstance(msg[2], dict) and isinstance(msg[2].get("count"), int),
            f"{self.label}: malformed COUNT response: {msg!r}",
        )
        return msg[2]

    def expect_closed(self, command, filters, sub_id, reason_fragment="", timeout=IO_TIMEOUT):
        if isinstance(filters, dict):
            filters = [filters]
        require(command in ("REQ", "COUNT"), f"invalid expect_closed command {command}")
        self.send([command, sub_id] + list(filters))
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TestFailure(
                    f"{self.label}: timeout waiting for CLOSED {command} sub={sub_id}; "
                    f"expected {reason_fragment!r}\n{self.traceback_text()}"
                )
            msg = self.recv(remaining)
            if msg is None or not isinstance(msg, list) or not msg:
                continue
            if msg[0] == "AUTH":
                continue
            if msg[0] == "CLOSED" and len(msg) >= 3 and msg[1] == sub_id:
                require(
                    reason_fragment in str(msg[2]),
                    f"{self.label}: CLOSED reason {msg[2]!r} does not contain "
                    f"{reason_fragment!r}",
                )
                return msg
            if msg[0] == "NOTICE":
                raise TestFailure(f"{self.label}: expected CLOSED but got NOTICE: {msg[1:]}")
            if msg[0] in ("EOSE", "COUNT") and len(msg) >= 2 and msg[1] == sub_id:
                raise TestFailure(f"{self.label}: {command} unexpectedly succeeded: {msg!r}")

    def expect_ok(self, event_id, timeout=IO_TIMEOUT):
        def is_ok(msg):
            return (
                isinstance(msg, list)
                and len(msg) >= 3
                and msg[0] == "OK"
                and msg[1] == event_id
            )

        return self.wait_for(is_ok, f"OK id={event_id}", timeout)

    def publish(self, ev, expect_accepted=True, reason_prefix=None, reason_contains=None):
        self.send(["EVENT", ev])

        def is_ok(msg):
            return (
                isinstance(msg, list)
                and len(msg) >= 3
                and msg[0] == "OK"
                and msg[1] == ev["id"]
            )

        msg = self.wait_for(is_ok, f"OK id={ev['id']}", IO_TIMEOUT)
        require(isinstance(msg[2], bool), f"{self.label}: malformed OK: {msg!r}")
        require(
            msg[2] is expect_accepted,
            f"{self.label}: OK accepted={msg[2]!r}, expected {expect_accepted!r}; msg={msg!r}",
        )
        reason = str(msg[3]) if len(msg) >= 4 else ""
        if reason_prefix is not None:
            require(
                reason.startswith(reason_prefix),
                f"{self.label}: OK reason {reason!r} does not start with {reason_prefix!r}",
            )
        if reason_contains is not None:
            require(
                reason_contains in reason,
                f"{self.label}: OK reason {reason!r} does not contain {reason_contains!r}",
            )
        return msg

    def drain(self, duration=0.4):
        out = []
        deadline = time.monotonic() + duration
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return out
            msg = self.recv(remaining)
            if msg is None:
                return out
            if isinstance(msg, list) and msg and msg[0] == "AUTH":
                continue
            out.append(msg)

    def collect_eose(self, n, timeout=IO_TIMEOUT):
        deadline = time.monotonic() + timeout
        eose = 0
        other = []
        while eose < n:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TestFailure(
                    f"{self.label}: timeout waiting for {n} EOSE; got {eose}\n"
                    f"{self.traceback_text()}"
                )
            msg = self.recv(remaining)
            if msg is None:
                continue
            if isinstance(msg, list) and msg and msg[0] == "AUTH":
                continue
            if msg[0] == "EOSE":
                eose += 1
            elif msg[0] == "CLOSED":
                raise TestFailure(f"{self.label}: CLOSED while waiting for EOSE: {msg!r}")
            elif msg[0] == "NOTICE":
                raise TestFailure(f"{self.label}: NOTICE while waiting for EOSE: {msg!r}")
            else:
                other.append(msg)
        return other

    def expect_disconnect(self, timeout=IO_TIMEOUT):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return False
            try:
                self.ws.settimeout(max(0.001, remaining))
                raw = self.ws.recv()
            except websocket.WebSocketTimeoutException:
                return False
            except Exception:
                return True
            if raw == "":
                return True


class RelayHarness:
    DEFAULT_CONFIG = {
        "max_event_size": 65536,
        "max_ws_payload": 131072,
        "max_req_filters": 200,
        "max_filter_limit": 500,
        "max_filter_limit_count": 10000,
        "max_subs": 200,
        "max_subs_low": 200,
        "max_matching": 16,
        "max_matching_high": 64,
        "max_conns_ip": 0,
        "max_conns_high": 0,
        "max_req_ip": 0,
        "max_req_high": 0,
        "max_req_global": 0,
        "max_neg_ip": 0,
        "max_neg_high": 0,
        "max_neg_global": 0,
        "max_event_ip": 0,
        "max_event_high": 0,
        "max_event_global": 0,
        "auth_enabled": True,
        "negentropy_enabled": True,
        "negentropy_max_sync": 1000,
        "plugin": "",
        "fanout_mode": "off",
        "fanout_extra": "",
    }

    def __init__(self, binary, root, seed=17001):
        self.binary = Path(binary).resolve()
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.factory = EventFactory(seed)
        self.db_dir = self.root / "db"
        self.db_dir.mkdir(exist_ok=True)
        self.wot_dir = self.root / "wot-db"
        self.wot_dir.mkdir(exist_ok=True)
        self.logs_dir = self.root / "logs"
        self.logs_dir.mkdir(exist_ok=True)
        self.suite_log_path = self.logs_dir / "suite.log"
        self.suite_log = self.suite_log_path.open("a", encoding="utf-8")
        self.generation = 0
        self.proc = None
        self.port = None
        self.url = None
        self.config_path = None
        self.relay_log_path = None
        self.start_kwargs = None
        self._write_wot_db()

    def _write_wot_db(self):
        env = lmdb.open(str(self.wot_dir), max_dbs=4, map_size=1 << 20)
        tru = env.open_db(b"tru")
        with env.begin(write=True) as txn:
            for name in ("high_a", "high_b", "high_c", "high_d", "high_1", "high_2", "high_3"):
                _, pub = self.factory.key(name)
                txn.put(bytes.fromhex(pub), struct.pack("<f", 0.5), db=tru)
        env.close()

    def log(self, text):
        self.suite_log.write(f"[{time.strftime('%Y-%m-%dT%H:%M:%S')}] {text}\n")
        self.suite_log.flush()

    @staticmethod
    def clean_env():
        env = os.environ.copy()
        for name in (
            "NSEC", "BUNKER_TOKEN", "http_proxy", "https_proxy",
            "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "all_proxy",
        ):
            env.pop(name, None)
        return env

    @staticmethod
    def free_port():
        for _ in range(100):
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            try:
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.bind(("127.0.0.1", 0))
                port = sock.getsockname()[1]
                if port >= 20000:
                    return port
            finally:
                sock.close()
        raise TestFailure("could not allocate a dynamic loopback port")

    def config_text(self, cfg, port):
        auth_enabled = "true" if cfg["auth_enabled"] else "false"
        service_url = f"ws://127.0.0.1:{port}" if cfg["auth_enabled"] else ""
        negentropy_enabled = "true" if cfg["negentropy_enabled"] else "false"
        plugin_json = json.dumps(str(cfg["plugin"]))
        info_pubkey = self.factory.key("info")[1]
        return f"""db = {json.dumps(str(self.db_dir) + "/")}
dbParams {{
    maxreaders = 64
    mapsize = 67108864
    noReadAhead = true
}}
events {{
    maxEventSize = {cfg['max_event_size']}
    rejectEventsNewerThanSeconds = 900
    rejectEventsOlderThanSeconds = 94608000
    rejectEphemeralEventsOlderThanSeconds = 60
    ephemeralEventsLifetimeSeconds = 3600
    ephemeralEventsMaxCount = 10000
    ephemeralEventsMaxBytes = 16777216
    maxNumTags = 2000
    maxTagValSize = 1024
}}
relay {{
    bind = "127.0.0.1"
    port = {port}
    nofiles = 0
    realIpHeader = "x-real-ip"
    auth {{
        enabled = {auth_enabled}
        serviceUrl = {json.dumps(service_url)}
        wotDbPath = {json.dumps(str(self.wot_dir))}
        wotHigh = "0.01"
    }}
    info {{
        name = "Conformance Relay"
        description = "Isolated relay conformance test instance"
        contact = "https://example.org/contact"
        pubkey = {json.dumps(info_pubkey)}
        icon = "https://example.org/icon.png"
        terms = "https://example.org/terms.txt"
    }}
    maxWebsocketPayloadSize = {cfg['max_ws_payload']}
    maxReqFilterSize = {cfg['max_req_filters']}
    autoPingSeconds = 55
    enableTcpKeepalive = false
    queryTimesliceBudgetMicroseconds = 10000
    maxFilterLimit = {cfg['max_filter_limit']}
    maxFilterLimitCount = {cfg['max_filter_limit_count']}
    maxSubsPerConnection = {cfg['max_subs']}
    maxSubsPerConnectionLowWot = {cfg['max_subs_low']}
    maxMatchingSubsPerConnection = {cfg['max_matching']}
    maxMatchingSubsPerConnectionHighWot = {cfg['max_matching_high']}
    maxConnsPerIP = {cfg['max_conns_ip']}
    maxConnsPerHighWot = {cfg['max_conns_high']}
    maxReqPerIPPerDecaSec = {cfg['max_req_ip']}
    maxReqPerHighWotPerDecaSec = {cfg['max_req_high']}
    maxReqPerDecaSecGlobal = {cfg['max_req_global']}
    maxNegPerIPPerDecaSec = {cfg['max_neg_ip']}
    maxNegPerHighWotPerDecaSec = {cfg['max_neg_high']}
    maxNegPerDecaSecGlobal = {cfg['max_neg_global']}
    maxEventPerIPPerDecaSec = {cfg['max_event_ip']}
    maxEventPerHighWotPerDecaSec = {cfg['max_event_high']}
    maxEventPerDecaSecGlobal = {cfg['max_event_global']}
    writePolicy {{
        plugin = {plugin_json}
        timeoutSeconds = 2
    }}
    writeFlush {{
        maxEvents = 256
        batchWindowMs = 0
        maxBytes = 0
    }}
    compression {{
        enabled = false
        slidingWindow = false
        fanoutEvents = false
    }}
    logging {{
        dumpInAll = false
        dumpInEvents = false
        dumpInReqs = false
        dbScanPerf = false
        invalidEvents = false
    }}
    numThreads {{
        ingester = 1
        reqWorker = 1
        reqMonitor = 1
        negentropy = 1
    }}
    negentropy {{
        enabled = {negentropy_enabled}
        maxSyncEvents = {cfg['negentropy_max_sync']}
    }}
    filterValidation {{
        enabled = false
    }}
    fanoutLimit {{
        mode = {json.dumps(cfg['fanout_mode'])}
        {cfg['fanout_extra']}
    }}
}}
"""

    def start(self, **overrides):
        if self.proc is not None:
            raise TestFailure("harness mistake: relay already running")
        cfg = dict(self.DEFAULT_CONFIG)
        cfg.update(overrides)
        self.start_kwargs = cfg
        self.generation += 1
        generation = self.generation
        self.port = self.free_port()
        self.url = f"ws://127.0.0.1:{self.port}"
        self.config_path = self.root / f"relay-{generation:02d}.conf"
        self.relay_log_path = self.logs_dir / f"relay-{generation:02d}.log"
        self.config_path.write_text(self.config_text(cfg, self.port), encoding="utf-8")
        output = self.relay_log_path.open("w", encoding="utf-8")
        self.proc = subprocess.Popen(
            [str(self.binary), "--config", str(self.config_path), "relay"],
            cwd=self.root,
            env=self.clean_env(),
            stdin=subprocess.DEVNULL,
            stdout=output,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
        output.close()
        self.log(
            f"START generation={generation} pid={self.proc.pid} port={self.port} "
            f"config={self.config_path} log={self.relay_log_path}"
        )
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                self.stop()
                raise TestFailure(
                    f"relay exited during startup; log={self.relay_log_path}\n"
                    f"{self.read_log_tail()}"
                )
            try:
                status, _, _ = self.http_request("/", headers={"Accept": "application/nostr+json"})
                if status == 200:
                    self.log(f"READY generation={generation} port={self.port}")
                    return self
            except OSError:
                pass
            time.sleep(0.05)
        self.stop()
        raise TestFailure(
            f"relay did not become ready; log={self.relay_log_path}\n{self.read_log_tail()}"
        )

    def stop(self):
        if self.proc is None:
            return
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        self.log(f"STOP pid={self.proc.pid} returncode={self.proc.returncode}")
        self.proc = None

    def restart(self):
        kwargs = self.start_kwargs or {}
        self.stop()
        return self.start(**kwargs)

    def close(self):
        self.stop()
        try:
            self.suite_log.close()
        except Exception:
            pass

    def client(self, label="client", real_ip=None, timeout=IO_TIMEOUT):
        require(self.url is not None, "relay is not started")
        return WSClient(self.url, label, timeout=timeout, real_ip=real_ip)

    def assert_alive(self):
        require(self.proc is not None and self.proc.poll() is None, "relay process is not running")

    def http_request(self, path="/", method="GET", headers=None, timeout=4):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=timeout)
        try:
            conn.request(method, path, headers=headers or {})
            response = conn.getresponse()
            body = response.read()
            return response.status, {k.lower(): v for k, v in response.getheaders()}, body
        finally:
            conn.close()

    def nip11(self):
        status, headers, body = self.http_request(
            "/", headers={"Accept": "application/nostr+json"}
        )
        require(status == 200, f"NIP-11 HTTP status {status}")
        require(
            headers.get("content-type", "").startswith("application/nostr+json"),
            f"NIP-11 content-type {headers.get('content-type')!r}",
        )
        return headers, json.loads(body)

    def metrics(self):
        status, _, body = self.http_request("/metrics")
        require(status == 200, f"metrics HTTP status {status}")
        out = {}
        for line in body.decode("utf-8", errors="replace").splitlines():
            if not line or line.startswith("#"):
                continue
            m = re.match(r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?\s+(\S+)$", line)
            if not m:
                continue
            name, labels_raw, value_raw = m.groups()
            labels = {}
            if labels_raw:
                for lm in re.finditer(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"', labels_raw):
                    labels[lm.group(1)] = lm.group(2)
            key = name
            if labels:
                key += "{" + ",".join(f'{k}="{labels[k]}"' for k in sorted(labels)) + "}"
            try:
                out[key] = float(value_raw)
            except ValueError:
                pass
        return out

    def metric(self, name, **labels):
        key = name
        if labels:
            key += "{" + ",".join(f'{k}="{labels[k]}"' for k in sorted(labels)) + "}"
        metrics = self.metrics()
        require(key in metrics, f"metric {key} missing")
        return metrics[key]

    def read_log_tail(self, max_bytes=20000):
        if self.relay_log_path is None or not self.relay_log_path.exists():
            return ""
        data = self.relay_log_path.read_bytes()
        return data[-max_bytes:].decode("utf-8", errors="replace")

    def read_log(self):
        if self.relay_log_path is None or not self.relay_log_path.exists():
            return ""
        return self.relay_log_path.read_text(encoding="utf-8", errors="replace")

    def wait_log(self, needle, count=1, timeout=8.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self.read_log().count(needle) >= count:
                return True
            time.sleep(0.1)
        raise TestFailure(
            f"log never contained {needle!r} x{count}; tail:\n{self.read_log_tail()}"
        )

    def wait_log_regex(self, pattern, timeout=8.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            m = re.search(pattern, self.read_log())
            if m:
                return m
            time.sleep(0.1)
        raise TestFailure(
            f"log never matched {pattern!r}; tail:\n{self.read_log_tail()}"
        )

    def sync_from(self, remote_url, filter_expr="{}", timeout=30):
        """Run strfry sync into a fresh database and return a harness for querying it.

        The returned harness is already started and must be closed by the caller.
        """
        sync_root = self.root / f"sync-{time.time_ns()}"
        sync_root.mkdir(parents=True)
        db_dir = sync_root / "sync-db"
        db_dir.mkdir()
        port = self.free_port()
        cfg_path = sync_root / "sync.conf"
        cfg_path.write_text(
            f"""db = {json.dumps(str(db_dir) + "/")}
dbParams {{
    maxreaders = 64
    mapsize = 67108864
    noReadAhead = true
}}
events {{
    rejectEventsNewerThanSeconds = 9999999999
    rejectEventsOlderThanSeconds = 9999999999
}}
relay {{
    bind = "127.0.0.1"
    port = {port}
    nofiles = 0
    auth {{
        enabled = false
        serviceUrl = ""
    }}
    negentropy {{
        enabled = true
        maxSyncEvents = 1000000
    }}
}}
""",
            encoding="utf-8",
        )
        cmd = [
            str(self.binary), "--config", str(cfg_path), "sync", remote_url,
            "--dir", "down", "--filter", filter_expr,
        ]
        result = subprocess.run(
            cmd,
            cwd=sync_root,
            env=self.clean_env(),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            timeout=timeout,
        )
        require(
            result.returncode == 0,
            f"strfry sync failed rc={result.returncode}: {result.stdout[-4000:]}",
        )
        target = RelayHarness(self.binary, sync_root / "target", seed=self.factory.seed)
        target.db_dir = db_dir
        target.logs_dir.mkdir(exist_ok=True)
        # Start the target relay from the config generated by target.start, but
        # point it at the synced database.
        target.start(auth_enabled=False, negentropy_enabled=True)
        return target


def make_temp_root(base=None):
    base = base or tempfile.gettempdir()
    Path(base).mkdir(parents=True, exist_ok=True)
    return Path(tempfile.mkdtemp(prefix="relay-conformance-", dir=base))
