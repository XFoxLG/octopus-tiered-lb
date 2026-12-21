"""Synthetic task and image HTTP acceptance; never contacts a real model service."""
import argparse
import base64
import collections
import http.client
import json
from email.parser import BytesParser
from email.policy import default
import os
from pathlib import Path
import re
import secrets
import socket
import struct
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def sse(choices, usage=None):
    event = {"id": "synthetic", "object": "chat.completion.chunk",
             "model": "synthetic-model", "choices": choices}
    if usage is not None:
        event["usage"] = usage
    return "data: " + json.dumps(event, ensure_ascii=False, separators=(",", ":")) + "\n\n"


def choice(index=0, text=None, finish=None, **fields):
    delta = dict(fields)
    if text is not None:
        delta["content"] = text
    return {"index": index, "delta": delta, "finish_reason": finish}


def parse_sse(wire):
    events, done = [], 0
    for frame in wire.replace("\r\n", "\n").split("\n\n"):
        payload = "\n".join(line[5:].lstrip(" ") for line in frame.splitlines() if line.startswith("data:"))
        if payload == "[DONE]":
            done += 1
        elif payload:
            events.append(json.loads(payload))
    return events, done


def fixture_png(size):
    """A real PNG with deterministic pixels, large enough to exercise SSE lines."""
    def chunk(kind, data):
        payload = kind + data
        return struct.pack("!I", len(data)) + payload + struct.pack("!I", zlib.crc32(payload))
    pixels = b"".join(b"\x00" + bytes((x * 17 + y * 31 + x * y * 7) % 256
                       for x in range(size * 3)) for y in range(size))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack("!IIBBBBB", size, size, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(pixels)) + chunk(b"IEND", b""))


def startup_commit_matches(log_text, expected_commit):
    """Match the exact abbreviated Commit banner field for the candidate SHA."""
    expected = expected_commit[:8]
    plain_text = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", log_text)
    return any(
        line.strip().startswith("Commit:")
        and line.strip().split(":", 1)[1].strip() == expected
        for line in plain_text.splitlines()
    )


def main():
    parser = argparse.ArgumentParser()
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--binary")
    source.add_argument("--image")
    parser.add_argument("--expected-commit", required=True)
    parser.add_argument("--expected-version", required=True)
    parser.add_argument("--report", required=True)
    args = parser.parse_args()
    if args.binary:
        args.binary = str(Path(args.binary).resolve())
    checks = []
    upstream_key = "synthetic-" + secrets.token_hex(12)
    errors = []
    lock = threading.Lock()
    counts = collections.Counter()
    active = {}
    polled = collections.defaultdict(threading.Event)
    cancelled = collections.defaultdict(threading.Event)
    ordinary_text = "LONG_E2E_BEGIN\n" + "这是用于验证传输的安全合成正文，记录平静的天气和日常工作。" * 27 + "\nLONG_E2E_END"
    usage = {"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18}
    final_png, preview_png = fixture_png(96), fixture_png(8)
    final_b64, preview_b64 = (base64.b64encode(data).decode() for data in (final_png, preview_png))
    assert len(final_b64) > 4096
    image_tool = {"type": "image_generation", "partial_images": 0, "input_fidelity": "high",
                  "input_image_mask": {"file_id": "file_synthetic_mask"}, "moderation": "low"}
    image_item = {"id": "ig_fixture", "type": "image_generation_call", "status": "completed",
                  "result": final_b64, "output_format": "png", "quality": "high", "size": "1024x1024"}
    tool_item = {"id": "fc_fixture", "type": "function_call", "call_id": "call_fixture",
                 "name": "describe", "arguments": '{"prompt":"blue"}'}
    image_response = {"id": "response_fixture", "model": "synthetic-model", "status": "completed",
                      "output": [tool_item, image_item],
                      "usage": {"input_tokens": 16, "output_tokens": 272, "total_tokens": 288}}
    chat_image_cases = {"responses_chat", "responses_compat_chat"}

    def ordered_response(case):
        if case in ("responses_terminal_image_tool", "responses_buffered_image_tool"):
            return {**image_response, "output": [image_item, tool_item]}
        return image_response

    def compatible_tool_wire(case):
        first = {"type": "response.function_call_arguments.delta", "output_index": 0,
                 "item_id": "fc_fixture", "call_id": "call_fixture", "name": "describe", "delta": '{"prompt":'}
        second = {"type": "response.function_call_arguments.delta", "output_index": 0, "delta": '"blue"}'}
        if case == "responses_compat_late":
            for field in ("item_id", "call_id", "name"):
                second[field] = first.pop(field)
        elif case == "responses_compat_repeated":
            for field in ("item_id", "call_id", "name"):
                second[field] = first[field]
        return "".join("data: " + json.dumps(event, separators=(",", ":")) + "\n\n" for event in (
            first, second, {"type": "response.completed", "response": {"status": "completed", "output": []}}))

    def image_response_wire(missing_terminal=False, image_first=False):
        tool_index, image_index = (1, 0) if image_first else (0, 1)
        events = [
            {"type": "response.created", "response": {"id": "response_fixture", "status": "in_progress"}},
            {"type": "response.output_item.added", "output_index": tool_index,
             "item": {**tool_item, "arguments": ""}},
            {"type": "response.function_call_arguments.delta", "output_index": tool_index,
             "item_id": "fc_fixture", "delta": '{"prompt":'},
            {"type": "response.output_item.added", "output_index": image_index,
             "item": {"id": "ig_fixture", "type": "image_generation_call", "status": "in_progress"}},
            {"type": "response.image_generation_call.partial_image", "output_index": image_index,
             "item_id": "ig_fixture", "partial_image_index": 0, "partial_image_b64": preview_b64},
            {"type": "response.function_call_arguments.delta", "output_index": tool_index,
             "item_id": "fc_fixture", "delta": '"blue"}'},
            {"type": "response.output_item.done", "output_index": tool_index, "item": tool_item},
            {"type": "response.output_item.done", "output_index": image_index, "item": image_item},
        ]
        if image_first:
            events.insert(1, events.pop(3))
        if not missing_terminal:
            terminal = {**image_response, "output": [image_item, tool_item]} if image_first else image_response
            events.append({"type": "response.completed", "response": terminal})
        return ": upstream-image-control\r\n\r\n" + "".join(
            "data: " + json.dumps(event, separators=(",", ":")) + "\r\n\r\n" for event in events)

    def failed_item_wire(case):
        if case == "responses_failed_image":
            item = {"id": "ig_failed", "type": "image_generation_call", "status": "failed", "result": None,
                    "error": {"type": "image_generation_error", "code": "fixture_image_failed", "message": "Synthetic image failure"}}
            terminal = {"status": "completed", "output": [item]}
            events = [{"type": "response.output_item.done", "output_index": 0, "item": item},
                      {"type": "response.completed", "response": terminal}]
        else:
            item = {"id": "fc_partial", "type": "function_call", "status": "incomplete", "call_id": "call_partial",
                    "name": "describe", "arguments": '{"prompt":'}
            terminal = {"status": "incomplete", "incomplete_details": {"reason": "max_output_tokens"}, "output": [item]}
            events = [{"type": "response.output_item.added", "output_index": 0, "item": {**item, "arguments": "", "status": "in_progress"}},
                      {"type": "response.function_call_arguments.delta", "output_index": 0, "item_id": "fc_partial", "delta": item["arguments"]},
                      {"type": "response.output_item.done", "output_index": 0, "item": item},
                      {"type": "response.incomplete", "response": terminal}]
        return "".join("data: " + json.dumps(event, separators=(",", ":")) + "\n\n" for event in events)

    image_wire = (": upstream-image-control\r\n\r\n"
                  + "event: image_generation.partial_image\r\ndata: "
                  + json.dumps({"type": "image_generation.partial_image", "partial_image_index": 0,
                                "b64_json": preview_b64}) + "\r\n\r\n"
                  + "event: image_generation.completed\r\ndata: "
                  + json.dumps({"type": "image_generation.completed", "b64_json": final_b64,
                                "usage": {"total_tokens": 288}}) + "\r\n\r\n")

    class Mock(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def send(self, body, status=200, headers=None):
            raw = body.encode() if isinstance(body, str) else json.dumps(body, ensure_ascii=False).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.send_header("Connection", "close")
            for key, value in (headers or {}).items():
                self.send_header(key, value)
            self.end_headers()
            try:
                self.wfile.write(raw)
            except (BrokenPipeError, ConnectionResetError):
                pass
            self.close_connection = True

        def send_stream(self, wire):
            raw = wire.encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(raw)))
            self.send_header("Connection", "close")
            self.end_headers()
            try:
                for offset in range(0, len(raw), 997):
                    self.wfile.write(raw[offset:offset + 997])
                    self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError):
                pass
            self.close_connection = True

        def read_body(self):
            if self.headers.get("Transfer-Encoding") != "chunked":
                return self.rfile.read(int(self.headers.get("Content-Length", "0")))
            body = bytearray()
            while True:
                size = int(self.rfile.readline().split(b";", 1)[0], 16)
                if size == 0:
                    assert self.rfile.readline() == b"\r\n"
                    return bytes(body)
                body.extend(self.rfile.read(size))
                assert self.rfile.read(2) == b"\r\n"

        def do_POST(self):
            target = urlsplit(self.path)
            if target.hostname != "192.0.2.1" or self.headers.get("Authorization") != "Bearer " + upstream_key:
                errors.append("mock received unexpected target/authentication")
                self.send({}, 400)
                return
            if target.path in ("/v1/images/generations", "/v1/images/edits", "/v1/responses"):
                raw = self.read_body()
                if self.headers.get("Content-Type", "").startswith("multipart/form-data"):
                    form = BytesParser(policy=default).parsebytes(
                        ("Content-Type: " + self.headers["Content-Type"] + "\r\n\r\n").encode() + raw)
                    fields = {part.get_param("name", header="content-disposition"): part for part in form.iter_parts()}
                    assert fields["model"].get_payload(decode=True) == b"provider-full/image_edit"
                    assert fields["image"].get_filename() == "synthetic.png"
                    assert fields["image"].get_payload(decode=True) == preview_png
                    assert fields["stream"].get_payload(decode=True) == b"true"
                    case, body = "image_edit", {"stream": True}
                else:
                    body = json.loads(raw)
                    case = body["model"].split("/", 1)[1]
                    if body["model"] != "provider-full/" + case:
                        errors.append("image model changed")
                with lock:
                    counts[(case, "post")] += 1
                if self.headers.get("X-Acceptance") != "preserved":
                    errors.append("image endpoint header lost")
                if target.path == "/v1/responses":
                    if case not in chat_image_cases and body.get("tools") != [image_tool]:
                        errors.append("Responses image tool fields changed")
                    if case in ("responses_failed_image", "responses_incomplete_tool"):
                        self.send_stream(failed_item_wire(case))
                    elif case in ("responses_compat_delta", "responses_compat_chat", "responses_compat_late", "responses_compat_repeated"):
                        self.send_stream(compatible_tool_wire(case))
                    elif case in ("responses_terminal_tool_image", "responses_terminal_image_tool"):
                        self.send_stream("data: " + json.dumps({"type": "response.completed", "response": ordered_response(case)}) + "\n\n")
                    elif body.get("stream"):
                        self.send_stream(image_response_wire(case == "responses_missing_terminal", case == "responses_image_first"))
                    else:
                        self.send(ordered_response(case))
                elif case == "image_error":
                    self.send({"error": {"message": "synthetic image failure", "code": "fixture_image_error",
                                         "type": "invalid_request_error"}}, 400)
                elif body.get("stream"):
                    self.send_stream(image_wire)
                else:
                    self.send({"created": 1, "data": [{"b64_json": final_b64}]})
                return
            if target.path.endswith("/cancel"):
                task_id = target.path.split("/")[-2]
                case = active[task_id]
                with lock:
                    counts[(case, "cancel")] += 1
                cancelled[case].set()
                self.send({"status": "cancelled"})
                return
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
            case = body["model"].split("/", 1)[1]
            if body["model"] != "provider-full/" + case or body.get("max_tokens") != 32768:
                errors.append("final model or output budget changed")
            if self.headers.get("X-Acceptance") != "preserved":
                errors.append("effective endpoint header was lost")
            with lock:
                counts[(case, "post")] += 1
            if target.path != "/v1/openai/tasks":
                errors.append("task request used direct completion endpoint")
                self.send({}, 400)
            elif case == "submission_unknown":
                self.send({"status": "queued"})
            else:
                task_id = "synthetic-task-" + case
                active[task_id] = case
                self.send({"id": task_id}, headers={"X-Request-ID": "synthetic-upstream", "CF-Ray": "synthetic-ray", "Rndr-Id": "synthetic-render"})

        def do_GET(self):
            target = urlsplit(self.path)
            if target.path == "/v1/models":
                if target.hostname != "192.0.2.1" or self.headers.get("Authorization") != "Bearer " + upstream_key or self.headers.get("X-Acceptance") != "preserved":
                    errors.append("image catalog authentication or target changed")
                with lock:
                    counts[("image_catalog", "get")] += 1
                self.send({"object": "list", "data": [{"id": "provider-full/image_sse"}, {"id": "provider-full/image_edit"}]})
                return
            case = active[target.path.split("/")[-1]]
            cursor = int(parse_qs(target.query)["after"][0])
            with lock:
                counts[(case, "get")] += 1
                ordinal = counts[(case, "get")]
            polled[case].set()
            if case == "query_retry" and ordinal == 1:
                self.send({"error": {"code": "temporarily_unavailable"}}, 503, {"Retry-After": "1"})
                return
            if case == "cancel":
                self.send({"status": "running", "done": False, "next_after": cursor, "chunks": []})
                return
            if case == "empty_batch" and ordinal == 1:
                self.send({"status": "running", "done": False, "next_after": 0, "chunks": []})
                return
            if case == "nonstream":
                self.send({"status": "completed", "done": True, "result": {
                    "id": "synthetic", "object": "chat.completion", "model": "synthetic-model",
                    "choices": [{"index": 0, "message": {"role": "assistant", "content": "safe complete"}, "finish_reason": "stop"}], "usage": usage}})
                return
            finish = "content_filter" if case.startswith("filter") else "max_tokens" if case == "length" else "stop"
            text = "" if case == "filter_empty" else ordinary_text if case == "normal" else "safe partial"
            wire = sse([choice(text=text, finish=finish)], usage) + "data: [DONE]\n\n"
            if case == "missing_finish":
                wire = sse([choice(text="safe partial")])
            elif case == "mixed_choices":
                wire = sse([choice(0, "safe first", "content_filter")]) + sse([choice(1, "safe second", "stop")], usage) + "data: [DONE]\n\n"
            elif case == "split":
                full = ": upstream-control\n\n" + sse([choice(role="assistant")]) + sse([choice(reasoning_content="safe thought")]) + wire
                split = full.index("safe partial") + 4
                if cursor == 0:
                    self.send({"status": "running", "done": False, "next_after": 1, "chunks": [full[:split]]})
                    return
                wire = full[split:]
            elif case == "duplicate_terminal":
                wire = sse([choice(text="safe partial", finish="stop")]) + sse([choice(finish="stop")], usage) + "data: [DONE]\n\n"
            self.send({"status": "completed", "done": True, "next_after": cursor + 1, "chunks": [wire]})

    proxy = ThreadingHTTPServer(("127.0.0.1", 0), Mock)
    proxy.daemon_threads = True
    thread = threading.Thread(target=proxy.serve_forever, daemon=True)
    thread.start()
    port = free_port()
    base = "http://127.0.0.1:" + str(port)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    token = None

    def api(path, body=None, auth=None):
        headers = {"Content-Type": "application/json"}
        if auth or token:
            headers["Authorization"] = "Bearer " + (auth or token)
        request = urllib.request.Request(base + path, data=None if body is None else json.dumps(body).encode(), headers=headers)
        with opener.open(request, timeout=12) as response:
            return json.load(response)["data"]

    with tempfile.TemporaryDirectory(prefix="octopus-http-acceptance-") as temp:
        directory = Path(temp)
        admin_password = secrets.token_urlsafe(24)
        values = {"OCTOPUS_SERVER_HOST": "127.0.0.1", "OCTOPUS_SERVER_PORT": str(port),
                  "OCTOPUS_DATABASE_TYPE": "sqlite", "OCTOPUS_AUTH_JWT_SECRET": secrets.token_hex(32),
                  "OCTOPUS_INITIAL_ADMIN_USERNAME": "acceptance", "OCTOPUS_INITIAL_ADMIN_PASSWORD": admin_password,
                  "OCTOPUS_EXTERNAL_LLM_PRICE_URL": "http://127.0.0.1:1/disabled"}
        container_name = "octopus-http-" + secrets.token_hex(6)
        if args.image:
            values.update(OCTOPUS_DATA_DIR="/acceptance/data", OCTOPUS_DATABASE_PATH="/acceptance/data/database.sqlite")
            command = ["docker", "run", "--rm", "--name", container_name, "--network", "host",
                       "--user", str(os.getuid()) + ":" + str(os.getgid()), "--entrypoint", "/app/octopus",
                       "-v", str(directory) + ":/acceptance"]
            for key, value in values.items():
                command.extend(["-e", key + "=" + value])
            command.extend([args.image, "start"])
            environment = os.environ.copy()
        else:
            values.update(OCTOPUS_DATA_DIR=str(directory / "data"), OCTOPUS_DATABASE_PATH=str(directory / "database.sqlite"))
            command = [args.binary, "start"]
            environment = {**os.environ, **values}
        log_path = directory / "app.log"
        with log_path.open("w") as log:
            process = subprocess.Popen(command, cwd=directory, env=environment, stdout=log, stderr=subprocess.STDOUT)
        try:
            deadline = time.monotonic() + 50
            while time.monotonic() < deadline:
                if process.poll() is not None:
                    raise AssertionError("candidate process exited during startup: " + log_path.read_text(errors="replace")[-4000:])
                try:
                    api("/api/v1/bootstrap/status")
                    break
                except (OSError, ValueError):
                    time.sleep(0.2)
            else:
                raise AssertionError("candidate did not start")
            token = api("/api/v1/user/login", {"username": "acceptance", "password": admin_password})["token"]
            assert api("/api/v1/update/now-version") == args.expected_version
            # The startup banner intentionally abbreviates the commit. Match its
            # exact Commit field so the SHA cannot be satisfied by another log line.
            assert startup_commit_matches(
                log_path.read_text(errors="replace"), args.expected_commit
            ), "startup commit does not match candidate"
            checks.append("source_identity")
            for key, value in {"relay_log_keep_enabled": "true", "relay_log_content_enabled": "false",
                               "retry_empty_output": "true", "relay_retry_count": "3", "relay_route_retries": "3"}.items():
                api("/api/v1/setting/set", {"key": key, "value": value})
            cases = ["normal", "filter_body", "filter_empty", "length", "mixed_choices", "split",
                     "empty_batch", "query_retry", "duplicate_terminal", "missing_finish", "submission_unknown", "nonstream", "cancel"]
            channel_payload = {"name": "synthetic-tasks", "type": 0, "enabled": True,
                               "model": ",".join("provider-full/" + case for case in cases),
                               "proxy_mode": "pool", "channel_proxy": "http://127.0.0.1:" + str(proxy.server_port),
                               "keys": [{"enabled": True, "channel_key": upstream_key}],
                               "connection_config": {"version": 2, "selection": "configured", "catalog": {"format": "manual"},
                                 "endpoints": [{"id": "synthetic-tasks", "protocol": "chat", "url": "http://192.0.2.1/v1", "url_mode": "base",
                                   "auth": "bearer", "forward_mode": "convert", "transport": "catie_tasks", "task_api_url": "http://192.0.2.1/v1/openai/tasks",
                                   "headers": [{"header_key": "X-Acceptance", "header_value": "preserved"}]}]}}
            channel = api("/api/v1/channel/create", channel_payload)
            key_id = channel["keys"][0]["id"]
            for case in cases:
                api("/api/v1/group/create", {"name": "accept-" + case, "endpoint_type": "chat", "mode": 3,
                    "first_token_time_out": 8, "attempt_time_out": 20, "hedge_enabled": True, "hedge_delay_ms": 1,
                    "stream_keepalive_enabled": True, "relay_retry_count": 3, "relay_route_retries": 3,
                    "items": [{"channel_id": channel["id"], "model_name": "provider-full/" + case, "priority": 1, "weight": 1}]})
            client_key = api("/api/v1/apikey/create", {"name": "synthetic-client", "enabled": True})
            downstream_key = client_key["api_key"]
            assert api("/api/v1/channel/list")[0]["connection_config"] == channel_payload["connection_config"]
            checks.append("task_configuration_save_readback")
            for case in cases:
                body = {"model": "accept-" + case, "stream": case != "nonstream", "max_tokens": 32768,
                        "messages": [{"role": "user", "content": "safe synthetic HTTP acceptance"}]}
                if case == "mixed_choices":
                    body["n"] = 2
                headers = {"Content-Type": "application/json", "Authorization": "Bearer " + downstream_key}
                if case == "filter_body":
                    headers["X-Conversation-ID"] = "synthetic-replay-session"
                request = urllib.request.Request(base + "/v1/chat/completions", data=json.dumps(body).encode(),
                    headers=headers)
                with opener.open(request, timeout=12) as response:
                    request_id = response.headers["X-Request-ID"]
                    if case == "cancel":
                        response.read(1)
                        assert polled[case].wait(4), "task did not start querying"
                        # Closing the real HTTP socket transmits cancellation to Gin.
                        response.fp.raw._sock.shutdown(socket.SHUT_RDWR)
                        response.close()
                        assert cancelled[case].wait(6), "client disconnect did not cancel task"
                        before = counts[(case, "get")]
                        time.sleep(0.6)
                        assert counts[(case, "get")] == before, "polling continued after cancellation"
                        checks.append("http_disconnect_stops_polling_and_cancels_once")
                        wire = ""
                    else:
                        wire = response.read().decode()
                if case == "cancel":
                    pass
                elif case == "nonstream":
                    result = json.loads(wire)
                    assert result["choices"][0]["message"]["content"] == "safe complete"
                    checks.append("buffered_result")
                else:
                    events, done = parse_sse(wire)
                    if case in ("missing_finish", "submission_unknown"):
                        assert done == 0 and sum("error" in event for event in events) == 1
                    else:
                        assert done == 1 and not any("error" in event for event in events), case
                        terms = [c["finish_reason"] for event in events for c in event.get("choices", []) if c.get("finish_reason")]
                        expected = ["content_filter", "stop"] if case == "mixed_choices" else ["content_filter"] if case.startswith("filter") else ["length"] if case == "length" else ["stop"]
                        assert terms == expected, (case, terms)
                        text = "".join(c.get("delta", {}).get("content") or "" for event in events for c in event.get("choices", []))
                        expected_text = ordinary_text if case == "normal" else "safe firstsafe second" if case == "mixed_choices" else "" if case == "filter_empty" else "safe partial"
                        assert text == expected_text, (case, "text changed")
                    checks.append(case + "_wire")
                    if case == "filter_body":
                        replay_request = urllib.request.Request(base + "/v1/chat/completions", data=json.dumps(body).encode(), headers=headers)
                        with opener.open(replay_request, timeout=12) as replay_response:
                            replay_wire = replay_response.read().decode()
                        assert replay_wire == wire, "replay changed accepted filter events or appended error"
                        assert counts[(case, "post")] == 1, "replay created a second task"
                        checks.append("filter_replay_same_events_no_new_task")
                # The server finishes its trace after the client receives EOF.
                # Wait for that real finalization, never substitute a fixture log.
                log_deadline = time.monotonic() + 4
                selected = []
                while time.monotonic() < log_deadline:
                    logs = api("/api/v1/log/list?page_size=50&model=accept-" + case)
                    selected = [entry for entry in logs if entry.get("trace_id") == request_id]
                    if selected:
                        break
                    time.sleep(0.05)
                assert len(selected) == 1, (case, "not exactly one business log", request_id,
                    [(entry.get("trace_id"), entry.get("request_model_name")) for entry in logs])
                detail = api("/api/v1/log/detail?id=" + str(selected[0]["id"]))
                diagnostics = detail["diagnostics"]
                task = diagnostics["task"]
                assert diagnostics["selected_attempt"] == 1 and task["transport"] == "catie_tasks"
                assert diagnostics["attempts"][0]["model"] == "provider-full/" + case
                assert diagnostics["attempts"][0]["key_id"] == key_id
                assert diagnostics["outbound_budget_state"] == "set" and diagnostics["outbound_max_tokens"] == 32768
                if case not in ("submission_unknown",):
                    assert diagnostics["network"]["timing_source"] == "task_submission"
                    assert task["deadline_at"] - task["started_at"] <= 1800_000
                if case.startswith("filter") or case == "length":
                    assert detail["generation_outcome"] == "failed"
                    assert detail["termination_cause"] == ("token_limit" if case == "length" else "content_filter")
                    assert diagnostics["terminal_source"] == "upstream_terminal"
                if case == "cancel":
                    assert task["cancel_state"] == "confirmed" and detail["generation_outcome"] == "failed"
                encoded = json.dumps(diagnostics)
                assert upstream_key not in encoded and "synthetic-task-" not in encoded and "safe partial" not in encoded
                checks.append(case + "_log_and_target")
            assert not errors, errors
            for case in cases:
                assert counts[(case, "post")] == 1, (case, "submission repeated")
            assert counts[("query_retry", "get")] == 2
            assert counts[("cancel", "cancel")] == 1

            image_checks_start = len(checks)
            image_cases = ["image_sse", "image_json", "image_edit", "image_error",
                           "responses_images", "responses_chat", "responses_missing_terminal", "responses_buffered",
                           "responses_failed_image", "responses_incomplete_tool",
                           "responses_terminal_tool_image", "responses_terminal_image_tool", "responses_buffered_image_tool",
                           "responses_compat_delta", "responses_compat_chat", "responses_compat_late", "responses_compat_repeated",
                           "responses_image_first"]
            image_channel_payload = {**channel_payload, "name": "synthetic-images",
                "model": ",".join("provider-full/" + case for case in image_cases),
                "relay_retry_count": 0,
                "connection_config": {"version": 3, "selection": "configured",
                    "catalog": {"format": "openai", "endpoint_id": "images"},
                    "endpoints": [{"id": identity, "protocol": protocol, "url": "http://192.0.2.1/v1",
                        "url_mode": "base", "auth": "bearer", "forward_mode": "convert",
                        "headers": [{"header_key": "X-Acceptance", "header_value": "preserved"}]}
                        for identity, protocol in [("images", "image_generation"), ("edits", "image_edit"), ("responses", "responses")]]}}
            catalog = api("/api/v1/channel/fetch-model", image_channel_payload)
            assert set(catalog) == {"provider-full/image_sse", "provider-full/image_edit"}
            assert counts[("image_catalog", "get")] == 1
            checks.append("image_catalog_uses_selected_endpoint_auth_and_headers")
            image_channel = api("/api/v1/channel/create", image_channel_payload)
            for case in image_cases:
                endpoint = "chat" if case in chat_image_cases else "responses" if case.startswith("responses_") else "image_generation"
                api("/api/v1/group/create", {"name": "accept-" + case, "endpoint_type": endpoint, "mode": 3,
                    "first_token_time_out": 8, "attempt_time_out": 20, "stream_keepalive_enabled": False,
                    "relay_retry_count": 0, "relay_route_retries": 0,
                    "items": [{"channel_id": image_channel["id"], "model_name": "provider-full/" + case,
                               "endpoint_id": "responses" if case.startswith("responses_") else "images", "priority": 1, "weight": 1}]})
            for case in image_cases:
                path = "/v1/responses" if case.startswith("responses_") and case not in chat_image_cases else "/v1/chat/completions" if case in chat_image_cases else "/v1/images/edits" if case == "image_edit" else "/v1/images/generations"
                body = {"model": "accept-" + case, "stream": case not in ("image_json", "responses_buffered", "responses_buffered_image_tool")}
                if path == "/v1/responses":
                    body.update(input="A blue circle", tools=[image_tool])
                elif case in chat_image_cases:
                    body["messages"] = [{"role": "user", "content": "A blue circle"}]
                else:
                    body["prompt"] = "A blue circle"
                content_type = "application/json"
                raw = json.dumps(body).encode()
                if case == "image_edit":
                    boundary = "synthetic-boundary"
                    raw = b"".join((f'--{boundary}\r\nContent-Disposition: form-data; name="{key}"\r\n\r\n{str(value).lower()}\r\n').encode()
                                   for key, value in body.items())
                    raw += (f'--{boundary}\r\nContent-Disposition: form-data; name="image"; filename="synthetic.png"\r\nContent-Type: image/png\r\n\r\n').encode() + preview_png
                    raw += f'\r\n--{boundary}--\r\n'.encode()
                    content_type = "multipart/form-data; boundary=" + boundary
                request = urllib.request.Request(base + path, data=raw,
                    headers={"Content-Type": content_type, "Authorization": "Bearer " + downstream_key})
                if case == "image_error":
                    try:
                        opener.open(request, timeout=12)
                    except urllib.error.HTTPError as error:
                        assert error.code == 400 and "fixture_image_error" in error.read().decode()
                    else:
                        raise AssertionError("image upstream error became success")
                else:
                    try:
                        with opener.open(request, timeout=12) as response:
                            wire = response.read().decode()
                    except urllib.error.HTTPError as error:
                        raise AssertionError((case, error.code, error.read().decode()[:1500])) from None
                    if case in ("image_sse", "image_edit"):
                        assert wire == image_wire, (case, "large SSE bytes changed")
                        events, done = parse_sse(wire)
                        assert done == 0 and base64.b64decode(events[-1]["b64_json"]) == final_png
                    elif case == "image_json":
                        assert base64.b64decode(json.loads(wire)["data"][0]["b64_json"]) == final_png
                    elif case in ("responses_buffered", "responses_buffered_image_tool"):
                        output = json.loads(wire)["output"]
                        assert [item["id"] for item in output] == [item["id"] for item in ordered_response(case)["output"]]
                        assert next(item for item in output if item["type"] == "function_call")["arguments"] == tool_item["arguments"]
                        assert base64.b64decode(next(item for item in output if item["type"] == "image_generation_call")["result"]) == final_png
                    elif case in ("responses_compat_delta", "responses_compat_chat", "responses_compat_late", "responses_compat_repeated"):
                        events, done = parse_sse(wire)
                        if case == "responses_compat_chat":
                            assert done == 1
                            tools = [tool for event in events for output_choice in event.get("choices", [])
                                     for tool in output_choice.get("delta", {}).get("tool_calls", [])]
                            assert any(tool.get("id") == "call_fixture" for tool in tools)
                            assert "".join(tool["function"].get("name", "") for tool in tools) == "describe"
                            assert "".join(tool["function"].get("arguments", "") for tool in tools) == tool_item["arguments"]
                        else:
                            assert done == 0
                            added = [event for event in events if event.get("type") == "response.output_item.added"]
                            terminals = [event for event in events if event.get("type") == "response.completed"]
                            assert len(added) == len(terminals) == 1
                            output = terminals[0]["response"]["output"]
                            assert len(output) == 1 and output[0]["id"] == added[0]["item"]["id"]
                            assert output[0]["call_id"] == "call_fixture" and output[0]["name"] == "describe" and output[0]["arguments"] == tool_item["arguments"]
                            assert all(event["item_id"] == added[0]["item"]["id"] for event in events
                                       if event.get("type", "").startswith("response.function_call_arguments."))
                    elif case in ("responses_terminal_tool_image", "responses_terminal_image_tool"):
                        events, done = parse_sse(wire)
                        expected = ordered_response(case)["output"]
                        assert done == 0
                        added = [event for event in events if event.get("type") == "response.output_item.added"]
                        terminals = [event for event in events if event.get("type") == "response.completed"]
                        assert [event["item"]["id"] for event in added] == [item["id"] for item in expected]
                        assert [event["output_index"] for event in added] == [0, 1]
                        assert len(terminals) == 1 and [item["id"] for item in terminals[0]["response"]["output"]] == [item["id"] for item in expected]
                        output = terminals[0]["response"]["output"]
                        assert next(item for item in output if item["type"] == "function_call")["arguments"] == tool_item["arguments"]
                        assert base64.b64decode(next(item for item in output if item["type"] == "image_generation_call")["result"]) == final_png
                    elif case == "responses_chat":
                        events, done = parse_sse(wire)
                        assert done == 1 and preview_b64 not in wire
                        parts = []
                        for event in events:
                            for output_choice in event.get("choices", []):
                                content = output_choice.get("delta", {}).get("content")
                                if isinstance(content, list):
                                    parts.extend(content)
                        assert len(parts) == 1 and parts[0]["image_url"]["url"] == "data:image/png;base64," + final_b64
                        arguments = "".join(tool["function"].get("arguments", "") for event in events for choice in event.get("choices", [])
                                            for tool in choice.get("delta", {}).get("tool_calls", []))
                        assert arguments == tool_item["arguments"]
                    elif case in ("responses_failed_image", "responses_incomplete_tool"):
                        events, done = parse_sse(wire)
                        assert done == 0
                        terminal_type = "response.completed" if case == "responses_failed_image" else "response.incomplete"
                        terminals = [event for event in events if event.get("type") == terminal_type]
                        assert len(terminals) == 1
                        output = terminals[0]["response"]["output"]
                        assert len(output) == 1 and output[0]["status"] == ("failed" if case == "responses_failed_image" else "incomplete")
                        if case == "responses_failed_image":
                            assert output[0]["id"] == "ig_failed" and not output[0].get("result")
                            assert output[0]["error"]["code"] == "fixture_image_failed"
                        else:
                            assert output[0]["id"] == "fc_partial" and output[0]["arguments"] == '{"prompt":'
                    else:
                        events, done = parse_sse(wire)
                        assert done == 0
                        finals = [event["item"] for event in events if event.get("type") == "response.output_item.done" and event["item"]["type"] == "image_generation_call"]
                        assert len(finals) == 1 and base64.b64decode(finals[0]["result"]) == final_png
                        terminals = [event for event in events if event.get("type") == "response.completed"]
                        if case == "responses_missing_terminal":
                            assert not terminals and sum(event.get("type") == "error" for event in events) == 1
                        else:
                            expected_ids = ["ig_fixture", "fc_fixture"] if case == "responses_image_first" else ["fc_fixture", "ig_fixture"]
                            assert len(terminals) == 1
                            output = terminals[0]["response"]["output"]
                            assert [item["id"] for item in output] == expected_ids
                            assert next(item for item in output if item["type"] == "function_call")["arguments"] == tool_item["arguments"]
                            assert base64.b64decode(next(item for item in output if item["type"] == "image_generation_call")["result"]) == final_png
                            assert [event["item"]["id"] for event in events if event.get("type") == "response.output_item.added"] == expected_ids
                            assert sum(event.get("type") == "response.image_generation_call.partial_image" for event in events) == 1
                            tool_events = [event for event in events if event.get("type", "").startswith("response.function_call_arguments.")]
                            assert all(event["output_index"] == (1 if case == "responses_image_first" else 0) for event in tool_events)
                assert counts[(case, "post")] == 1, (case, "image request resubmitted")
                checks.append(case + "_http_bytes_and_result")
            assert not errors, errors
            stats = api("/api/v1/apikey/stats", auth=downstream_key)["stats"]
            assert stats["request_success"] + stats["request_failed"] == len(cases) + len(image_cases), "recovery/replay doubled business requests"
            checks.append("single_submission_and_single_business_accounting")
            report = {"schema_version": 1, "source_commit": args.expected_commit, "version": args.expected_version,
                      "image": args.image, "checks": checks, "status": "passed", "synthetic": True,
                      "image_checks": checks[image_checks_start:],
                      "real_provider_contract": "not_verified", "client_saved_response": "not_verified"}
            Path(args.report).write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
            print("PASS: synthetic process HTTP acceptance (" + str(len(checks)) + " checks), source " + args.expected_commit)
        finally:
            if args.image:
                subprocess.run(["docker", "stop", "--time", "5", container_name], capture_output=True, timeout=15)
            else:
                process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
            proxy.shutdown()
            proxy.server_close()


if __name__ == "__main__":
    main()
