#!/usr/bin/env python3
"""Isolated synthetic acceptance smoke for the v0.2 write-preview CLI.

The default (outer) mode creates a retained evidence directory and enters a
fresh bubblewrap user, mount, PID, and network namespace.  The inner mode is
deliberately unusable without the outer namespace guards.
"""

from __future__ import annotations

import argparse
import datetime as dt
import fcntl
import http.server
import ipaddress
import json
import os
import pathlib
import pty
import select
import shutil
import ssl
import subprocess
import sys
import tempfile
import termios
import threading
import time
import urllib.parse


MARKER_TEXT = "jiractl synthetic write-preview namespace v1\n"
PASSPHRASE = b"synthetic approval phrase"
SYNTHETIC_PAT = "synthetic-pat-not-a-real-credential"
MERGE_REQUEST_URL = "https://git.example.invalid/group/project/-/merge_requests/5"
START_STATUS_IDS = ("11", "13", "12")
START_TRANSITION_ID = "41"
WORKING_STATUS_ID = "40"
HANDOFF_BODY = (
    "Synthetic deployment complete\n"
    "Стенд: isolated-smoke\n"
    "Версия: 0.2.synthetic\n"
    "Выкладка: https://deploy.example.invalid/synthetic/42\n"
    "All evidence is local"
)


def write_result(evidence_dir: pathlib.Path, result: dict) -> None:
    evidence_dir.mkdir(parents=True, exist_ok=True)
    target = evidence_dir / "result.json"
    target.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    target.chmod(0o600)


def namespace_id(kind: str) -> str:
    return os.readlink(f"/proc/self/ns/{kind}")


def mount_types() -> dict[str, str]:
    mounts: dict[str, str] = {}
    for line in pathlib.Path("/proc/self/mountinfo").read_text(encoding="utf-8").splitlines():
        left, right = line.split(" - ", 1)
        mountpoint = left.split()[4].replace("\\040", " ")
        mounts[mountpoint] = right.split()[0]
    return mounts


def assert_inner_guards() -> dict:
    if os.environ.get("JIRACTL_BWRAP_SMOKE") != "isolated-v1":
        raise RuntimeError("inner mode requires the outer bwrap marker")
    if os.geteuid() != 0 or os.getegid() != 0:
        raise RuntimeError("inner namespace must map the isolated user to uid/gid 0")

    namespaces = {}
    for kind, variable in (("mnt", "PARENT_MNT_NS"), ("net", "PARENT_NET_NS"), ("user", "PARENT_USER_NS")):
        current = namespace_id(kind)
        parent = os.environ.get(variable, "")
        if not parent or current == parent:
            raise RuntimeError(f"{kind} namespace was not isolated")
        namespaces[kind] = current

    marker = pathlib.Path("/sandbox-marker")
    if marker.read_text(encoding="utf-8") != MARKER_TEXT:
        raise RuntimeError("read-only sandbox marker is missing or changed")
    try:
        marker.write_text("changed", encoding="utf-8")
    except OSError:
        pass
    else:
        raise RuntimeError("sandbox marker is writable")

    mounts = mount_types()
    if mounts.get("/") != "tmpfs" or mounts.get("/etc") != "tmpfs" or mounts.get("/tmp") != "tmpfs":
        raise RuntimeError(f"expected tmpfs roots, got /={mounts.get('/')} /etc={mounts.get('/etc')} /tmp={mounts.get('/tmp')}")
    if pathlib.Path("/etc/passwd").exists() or set(pathlib.Path("/home").iterdir()) != {pathlib.Path("/home/smoke")}:
        raise RuntimeError("host /etc or home leaked into the namespace")
    return {"namespaces_distinct": True, "root_tmpfs": True, "etc_tmpfs": True, "tmp_tmpfs": True, "marker_read_only": True}


class JiraState:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.summary = "initial synthetic summary"
        self.description = "initial synthetic description"
        self.status_id = "12"
        # Ownership is part of every synthetic issue response.  Keep the
        # fixture explicit so reconciliation can distinguish an unassigned
        # issue from one assigned to the current or another user.
        self.assignee: dict | None = None
        self.omit_assignee = False
        self.issue_type_id = "100"
        self.show_assignee_on_start = True
        self.comments: dict[str, dict] = {
            "499": {
                "id": "499",
                "body": "unrelated comment present before the handoff",
                "author": {"key": "synthetic-owner"},
            }
        }
        self.next_comment = 500
        self.requests: list[dict] = []
        self.transition_payloads: list[dict] = []
        self.delay_next_transition_response = False
        self.deny_issue_read = False
        self.writes = {"comment": 0, "update": 0, "transition": 0}


class JiraHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "SyntheticJira/0.2"

    @property
    def state(self) -> JiraState:
        return self.server.state  # type: ignore[attr-defined]

    def log_message(self, _format: str, *_args: object) -> None:
        return

    def read_body(self) -> bytes:
        length = int(self.headers.get("Content-Length", "0"))
        return self.rfile.read(length) if length else b""

    def record(self, body: bytes) -> None:
        with self.state.lock:
            self.state.requests.append(
                {
                    "method": self.command,
                    "path": urllib.parse.urlsplit(self.path).path,
                    "query": urllib.parse.urlsplit(self.path).query,
                    "body_sha256": __import__("hashlib").sha256(body).hexdigest() if body else None,
                }
            )

    def send_json(self, status: int, value: object) -> None:
        encoded = json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def send_empty(self, status: int) -> None:
        self.send_response(status)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def authorized(self) -> bool:
        if self.headers.get("Authorization") == "Bearer " + SYNTHETIC_PAT:
            return True
        self.send_json(401, {"error": "synthetic authentication required"})
        return False

    def issue(self) -> dict:
        with self.state.lock:
            summary = self.state.summary
            description = self.state.description
            status_id = self.state.status_id
            assignee = self.state.assignee
        status_names = {
            "10": "Ready",
            "11": "Reopened",
            "12": "Open",
            "13": "Backlog",
            "20": "Deployed",
            "40": "Working",
            "50": "Code Review",
            "52": "Code Validation",
        }
        return {
            "id": "10001",
            "key": "APP-1",
            "fields": {
                "project": {"id": "200"},
                "issuetype": {"id": self.state.issue_type_id},
                "status": {"id": status_id, "name": status_names[status_id]},
                "summary": summary,
                "description": description,
                **({} if self.state.omit_assignee else {"assignee": assignee}),
            },
        }

    def do_GET(self) -> None:  # noqa: N802
        body = b""
        self.record(body)
        if not self.authorized():
            return
        path = urllib.parse.urlsplit(self.path).path
        if path == "/rest/api/2/myself":
            self.send_json(200, {"name": "synthetic-owner", "key": "synthetic-owner"})
        elif path in ("/rest/api/2/issue/APP-1", "/rest/api/2/issue/10001"):
            with self.state.lock:
                denied = self.state.deny_issue_read
            if denied:
                self.send_json(403, {})
            else:
                self.send_json(200, self.issue())
        elif path in ("/rest/api/2/issue/APP-1/editmeta", "/rest/api/2/issue/10001/editmeta"):
            self.send_json(
                200,
                {
                    "fields": {
                        "summary": {
                            "name": "Summary",
                            "required": True,
                            "schema": {"type": "string"},
                            "operations": ["set"],
                        },
                        "description": {
                            "name": "Description",
                            "required": False,
                            "schema": {"type": "string"},
                            "operations": ["set"],
                        }
                    }
                },
            )
        elif path in ("/rest/api/2/issue/APP-1/transitions", "/rest/api/2/issue/10001/transitions"):
            with self.state.lock:
                status_id = self.state.status_id
            review_target = "52" if self.state.issue_type_id == "101" else "50"
            if status_id in START_STATUS_IDS:
                transitions = [
                    {
                        "id": START_TRANSITION_ID,
                        "name": "Start Work",
                        "to": {"id": WORKING_STATUS_ID, "name": "Working"},
                        "fields": {"assignee": {"required": False, "schema": {"type": "user"}, "operations": ["set"]}}
                        if self.state.show_assignee_on_start else {},
                    }
                ]
            else:
                transitions = {
                    "10": [{"id": "31", "name": "Deploy", "to": {"id": "20", "name": "Deployed"}, "fields": {}}],
                    WORKING_STATUS_ID: [
                        {"id": "51", "name": "Code Review", "to": {"id": review_target, "name": "Code Review" if review_target == "50" else "Code Validation"}, "fields": {}}
                    ],
                }.get(status_id, [])
            self.send_json(
                200,
                {"transitions": transitions},
            )
        elif path.startswith(("/rest/api/2/issue/APP-1/comment/", "/rest/api/2/issue/10001/comment/")):
            comment_id = path.rsplit("/", 1)[1]
            with self.state.lock:
                comment = self.state.comments.get(comment_id)
            if comment is None:
                self.send_json(404, {})
            else:
                self.send_json(200, comment)
        elif path in ("/rest/api/2/issue/APP-1/comment", "/rest/api/2/issue/10001/comment"):
            query = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)
            start_at = int(query.get("startAt", ["0"])[0])
            max_results = int(query.get("maxResults", ["50"])[0])
            with self.state.lock:
                all_comments = [value for _, value in sorted(self.state.comments.items())]
            comments = all_comments[start_at : start_at + max_results]
            self.send_json(200, {"startAt": start_at, "comments": comments, "total": len(all_comments)})
        else:
            self.send_json(404, {})

    def do_POST(self) -> None:  # noqa: N802
        body = self.read_body()
        self.record(body)
        if not self.authorized():
            return
        path = urllib.parse.urlsplit(self.path).path
        payload = json.loads(body)
        if path == "/rest/api/2/issue/10001/comment":
            with self.state.lock:
                comment_id = str(self.state.next_comment)
                self.state.next_comment += 1
                self.state.comments[comment_id] = {
                    "id": comment_id,
                    "body": payload["body"],
                    "author": {"key": "synthetic-owner"},
                    **({"visibility": payload["visibility"]} if "visibility" in payload else {}),
                }
                self.state.writes["comment"] += 1
            self.send_json(201, {"id": comment_id})
        elif path == "/rest/api/2/issue/10001/transitions":
            with self.state.lock:
                status_id = self.state.status_id
            transition_id = payload.get("transition", {}).get("id")
            if status_id in START_STATUS_IDS and transition_id == START_TRANSITION_ID:
                target_status_id = WORKING_STATUS_ID
            else:
                target_status_id = {("10", "31"): "20", (WORKING_STATUS_ID, "51"): "52" if self.state.issue_type_id == "101" else "50"}.get(
                    (status_id, transition_id)
                )
            expected_payload = {"transition": {"id": transition_id}}
            if status_id in START_STATUS_IDS and transition_id == START_TRANSITION_ID:
                with self.state.lock:
                    if self.state.assignee is None:
                        expected_payload["fields"] = {"assignee": {"name": "synthetic-owner"}}
            inline_comment = None
            if (status_id, transition_id) == ("10", "31") and "update" in payload:
                inline_comment = {"body": HANDOFF_BODY}
                expected_payload["update"] = {"comment": [{"add": inline_comment}]}
            if target_status_id is None or payload != expected_payload:
                self.send_json(400, {})
                return
            with self.state.lock:
                self.state.transition_payloads.append(payload)
                self.state.status_id = target_status_id
                if "fields" in payload and "assignee" in payload["fields"]:
                    self.state.assignee = {"key": "synthetic-owner", "displayName": "Synthetic Owner", **payload["fields"]["assignee"]}
                if inline_comment is not None:
                    comment_id = str(self.state.next_comment)
                    self.state.next_comment += 1
                    self.state.comments[comment_id] = {
                        "id": comment_id,
                        "body": inline_comment["body"],
                        "author": {"key": "synthetic-owner"},
                        **({"visibility": inline_comment["visibility"]} if "visibility" in inline_comment else {}),
                    }
                self.state.writes["transition"] += 1
                delay_response = self.state.delay_next_transition_response
                self.state.delay_next_transition_response = False
            if delay_response:
                time.sleep(2)
            try:
                self.send_empty(204)
            except OSError:
                # The caller deadline deliberately expires after Jira applies
                # the synthetic transition but before it observes the 204.
                return
        else:
            self.send_json(404, {})

    def do_PUT(self) -> None:  # noqa: N802
        body = self.read_body()
        self.record(body)
        if not self.authorized():
            return
        path = urllib.parse.urlsplit(self.path).path
        payload = json.loads(body)
        if (
            path != "/rest/api/2/issue/10001"
            or set(payload) != {"fields"}
            or not payload["fields"]
            or not set(payload["fields"]).issubset({"summary", "description"})
        ):
            self.send_json(400, {})
            return
        with self.state.lock:
            if "summary" in payload["fields"]:
                self.state.summary = payload["fields"]["summary"]
            if "description" in payload["fields"]:
                self.state.description = payload["fields"]["description"]
            self.state.writes["update"] += 1
        self.send_empty(204)


class JiraServer(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, address: tuple[str, int], state: JiraState):
        super().__init__(address, JiraHandler)
        self.state = state


def generate_tls(work: pathlib.Path) -> tuple[pathlib.Path, pathlib.Path]:
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import rsa
    from cryptography.x509.oid import NameOID

    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "0.0.0.0")])
    now = dt.datetime.now(dt.timezone.utc)
    certificate = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - dt.timedelta(minutes=1))
        .not_valid_after(now + dt.timedelta(days=1))
        .add_extension(x509.SubjectAlternativeName([x509.IPAddress(ipaddress.ip_address("0.0.0.0"))]), critical=False)
        .sign(key, hashes.SHA256())
    )
    key_path, cert_path = work / "tls-key.pem", work / "tls-cert.pem"
    key_path.write_bytes(
        key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption())
    )
    key_path.chmod(0o600)
    cert_path.write_bytes(certificate.public_bytes(serialization.Encoding.PEM))
    cert_path.chmod(0o644)
    return key_path, cert_path


def generate_approval_key(work: pathlib.Path) -> tuple[pathlib.Path, str]:
    from cryptography.hazmat.primitives import serialization
    from cryptography.hazmat.primitives.asymmetric import ed25519

    private = ed25519.Ed25519PrivateKey.generate()
    encoded = private.private_bytes(
        serialization.Encoding.PEM,
        serialization.PrivateFormat.OpenSSH,
        serialization.BestAvailableEncryption(PASSPHRASE),
    )
    try:
        serialization.load_ssh_private_key(encoded, password=None)
    except (TypeError, ValueError):
        pass
    else:
        raise RuntimeError("synthetic OpenSSH approval key is not encrypted")
    serialization.load_ssh_private_key(encoded, password=PASSPHRASE)
    private_path = work / "approval-key"
    private_path.write_bytes(encoded)
    private_path.chmod(0o600)
    public = private.public_key().public_bytes(serialization.Encoding.OpenSSH, serialization.PublicFormat.OpenSSH).decode("ascii")
    return private_path, public


def pty_command(command: list[str], env: dict[str, str], responses: list[tuple[bytes, bytes]], timeout: float = 30.0) -> bytes:
    master, slave = pty.openpty()

    def child_setup() -> None:
        os.setsid()
        fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

    process = subprocess.Popen(
        command,
        stdin=slave,
        stdout=slave,
        stderr=slave,
        env=env,
        close_fds=True,
        preexec_fn=child_setup,
    )
    os.close(slave)
    captured = bytearray()
    sent = [False] * len(responses)
    deadline = time.monotonic() + timeout
    try:
        while process.poll() is None or time.monotonic() < deadline:
            if time.monotonic() >= deadline:
                process.kill()
                raise RuntimeError("PTY command timed out")
            ready, _, _ = select.select([master], [], [], 0.1)
            if ready:
                try:
                    chunk = os.read(master, 65536)
                except OSError:
                    chunk = b""
                if chunk:
                    captured.extend(chunk)
                    if len(captured) > 2 << 20:
                        process.kill()
                        raise RuntimeError("PTY output exceeded 2 MiB")
                    for index, (prompt, answer) in enumerate(responses):
                        if not sent[index] and prompt in captured:
                            os.write(master, answer + b"\n")
                            sent[index] = True
            if process.poll() is not None:
                break
        return_code = process.wait(timeout=2)
    finally:
        os.close(master)
    if return_code != 0 or not all(sent):
        raise RuntimeError(f"interactive command failed with exit {return_code}; prompts completed={sent}")
    return bytes(captured)


def cli(binary: pathlib.Path, config: pathlib.Path, env: dict[str, str], args: list[str], expected: int = 0) -> dict:
    command = [str(binary), "--config", str(config), "--profile", "smoke", "--format", "json", *args]
    completed = subprocess.run(
        command,
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        timeout=30,
        check=False,
    )
    try:
        response = json.loads(completed.stdout)
    except json.JSONDecodeError as error:
        raise RuntimeError(f"CLI returned non-JSON output with exit {completed.returncode}") from error
    if completed.returncode != expected:
        code = (response.get("error") or {}).get("code")
        raise RuntimeError(f"CLI exit {completed.returncode}, expected {expected}, code={code}")
    if expected == 0 and response.get("status") != "ok":
        raise RuntimeError(f"CLI success response has status {response.get('status')!r}")
    return response


def approve_medium(
    binary: pathlib.Path,
    config: pathlib.Path,
    env: dict[str, str],
    plan_ref: str,
    expected_preview: bytes | None = None,
) -> bytes:
    responses = [(b"Type yes to approve: ", b"yes"), (b"Key passphrase: ", PASSPHRASE)]
    preview = pty_command(
        [str(binary), "--config", str(config), "--profile", "smoke", "--format", "json", "change", "approve", plan_ref],
        env,
        responses,
    )
    if expected_preview is not None and expected_preview not in preview:
        raise RuntimeError("approval preview omitted required evidence")
    if preview.count(b"Type yes to approve: ") != 1 or preview.count(b"Key passphrase: ") != 1:
        raise RuntimeError("medium approval did not use exactly one confirmation and one signature")
    shown = cli(binary, config, env, ["change", "show", plan_ref])
    if shown["data"]["state"] != "approved":
        raise RuntimeError("approved plan did not persist approved state")
    return preview


def plan(binary: pathlib.Path, config: pathlib.Path, env: dict[str, str], operation: str, input_path: pathlib.Path) -> str:
    response = cli(binary, config, env, ["change", "plan", "--operation", operation, "--input", str(input_path)])
    plan_ref = response["data"]["plan_ref"]
    shown = cli(binary, config, env, ["change", "show", plan_ref])
    if shown["data"]["state"] != "planned" or shown["data"]["plan"]["plan_ref"] != plan_ref:
        raise RuntimeError("new plan did not persist exact planned state")
    return plan_ref


def save_input(work: pathlib.Path, name: str, value: dict) -> pathlib.Path:
    path = work / name
    path.write_text(json.dumps(value, ensure_ascii=False, separators=(",", ":")) + "\n", encoding="utf-8")
    path.chmod(0o600)
    return path


def run_inner(binary: pathlib.Path, evidence_dir: pathlib.Path) -> int:
    guards = assert_inner_guards()
    work = pathlib.Path("/work")
    work.mkdir(mode=0o700, exist_ok=True)
    key_path, cert_path = generate_tls(work)
    approval_key, public_key = generate_approval_key(work)

    state = JiraState()
    server = JiraServer(("0.0.0.0", 0), state)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.minimum_version = ssl.TLSVersion.TLSv1_2
    tls.load_cert_chain(certfile=cert_path, keyfile=key_path)
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    server_thread = threading.Thread(target=server.serve_forever, daemon=True)
    server_thread.start()
    base_url = f"https://0.0.0.0:{server.server_port}"

    config = work / "config.toml"
    config.write_text(
        "[profiles.smoke]\n"
        f"base_url = {json.dumps(base_url)}\n"
        f"ca_bundle = {json.dumps(str(cert_path))}\n"
        'deployment = "server_dc"\n'
        'pat_env = "JIRACTL_SYNTHETIC_PAT"\n'
        "artifact_quota_bytes = 16777216\n"
        "artifact_retention_days = 1\n",
        encoding="utf-8",
    )
    config.chmod(0o600)
    policy_dir = pathlib.Path("/etc/jiractl")
    policy_dir.mkdir(mode=0o755, exist_ok=True)
    policy = policy_dir / "write-policy.toml"
    policy.write_text(
        "version = 1\n\n"
        "[approval]\n"
        f"private_key_path = {json.dumps(str(approval_key))}\n"
        f"trusted_public_key = {json.dumps(public_key + ' synthetic-smoke')}\n\n"
        "[[sites]]\n"
        f"base_url = {json.dumps(base_url)}\n"
        'pat_env = "JIRACTL_SYNTHETIC_PAT"\n'
        f"ca_bundle = {json.dumps(str(cert_path))}\n\n"
        "[[sites.projects]]\n"
        'id = "200"\n\n'
        "[[sites.projects.rules]]\n"
        'operation = "comment.add"\n'
        'risk = "low"\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.update"\n'
        'risk = "medium"\n\n'
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "11"\n'
        'transition_id = "41"\n'
        'to_status_id = "40"\n'
        'risk = "low"\n'
        'take_work = true\n'
        'issue_type_ids = ["100"]\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "12"\n'
        'transition_id = "41"\n'
        'to_status_id = "40"\n'
        'risk = "low"\n'
        'take_work = true\n'
        'issue_type_ids = ["100"]\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "13"\n'
        'transition_id = "41"\n'
        'to_status_id = "40"\n'
        'risk = "low"\n'
        'take_work = true\n'
        'issue_type_ids = ["100"]\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "40"\n'
        'transition_id = "51"\n'
        'to_status_id = "50"\n'
        'risk = "low"\n'
        'issue_type_ids = ["100"]\n'
        "require_merge_request_url = true\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "40"\n'
        'transition_id = "51"\n'
        'to_status_id = "52"\n'
        'risk = "low"\n'
        'issue_type_ids = ["101"]\n'
        "require_merge_request_url = true\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "10"\n'
        'transition_id = "31"\n'
        'to_status_id = "20"\n'
        'risk = "low"\n'
        "handoff = true\n",
        encoding="utf-8",
    )
    policy.chmod(0o644)

    env = {
        "PATH": "/usr/bin:/bin",
        "HOME": "/home/smoke",
        "XDG_STATE_HOME": "/state",
        "JIRACTL_SYNTHETIC_PAT": SYNTHETIC_PAT,
        "LANG": "C.UTF-8",
    }
    summary: dict[str, object] = {"guards": guards, "binary": str(binary), "operations": {}}
    try:
        edit = cli(binary, config, env, ["metadata", "edit", "APP-1"])["data"]
        description = edit["metadata"]["fields"]["description"]
        summary_field = edit["metadata"]["fields"]["summary"]
        if (
            edit["issue_id"] != "10001"
            or description["name"] != "Description"
            or summary_field["name"] != "Summary"
            or "allowedValues" in description
        ):
            raise RuntimeError("edit discovery lost target identity or field metadata")
        summary["metadata_discovery"] = True

        start_input = save_input(work, "claim.json", {"issue": "APP-1", "transition_id": START_TRANSITION_ID})
        plan_args = ["change", "plan", "--operation", "issue.transition", "--input", str(start_input)]
        original_ref = plan(binary, config, env, "issue.transition", start_input)
        state.assignee = {"key": "other", "name": "other"}
        cli(binary, config, env, ["change", "apply", original_ref], expected=7)
        cli(binary, config, env, plan_args, expected=7)
        state.assignee = None
        state.omit_assignee = True
        cli(binary, config, env, plan_args, expected=7)
        state.omit_assignee = False
        state.show_assignee_on_start = False
        cli(binary, config, env, plan_args, expected=7)
        state.issue_type_id = "101"
        state.assignee = {"key": "synthetic-owner", "name": "synthetic-owner"}
        cli(binary, config, env, plan_args, expected=12)
        state.issue_type_id = "100"
        if any(req["method"] != "GET" for req in state.requests):
            raise RuntimeError("failed start-work preconditions caused a write")
        start_plan_refs = {}
        for start_status_id in START_STATUS_IDS:
            with state.lock:
                state.status_id = start_status_id
            start_workflow = cli(binary, config, env, ["metadata", "transitions", "APP-1"])["data"]
            start_edge = start_workflow["metadata"]["transitions"][0]
            if (
                start_workflow["project_id"],
                start_workflow["from_status_id"],
                start_edge["id"],
                start_edge["to"]["id"],
            ) != ("200", start_status_id, START_TRANSITION_ID, WORKING_STATUS_ID):
                raise RuntimeError(f"start-work discovery returned the wrong edge for status {start_status_id}")
            start_input = save_input(
                work,
                f"start-work-{start_status_id}.json",
                {"issue": "APP-1", "transition_id": start_edge["id"]},
            )
            start_ref = plan(binary, config, env, "issue.transition", start_input)
            shown = cli(binary, config, env, ["change", "show", start_ref])["data"]
            if "synthetic-owner" not in shown.get("ownership_summary", ""):
                raise RuntimeError("start plan did not identify the intended assignee")
            cli(binary, config, env, ["change", "apply", start_ref])
            start_reconcile = cli(binary, config, env, ["change", "reconcile", start_ref])["data"]
            if start_reconcile.get("observed_status_id") != WORKING_STATUS_ID:
                raise RuntimeError(f"start-work transition from {start_status_id} did not reach Working")
            if not all(start_reconcile.get(k) is True for k in ("matches", "status_matches", "assignee_matches")):
                raise RuntimeError("incomplete start-work reconciliation")
            start_plan_refs[start_status_id] = start_ref
            if not state.show_assignee_on_start:
                state.show_assignee_on_start = True
                state.assignee = None

        state.assignee = {"key": "other", "name": "other"}
        changed_owner = cli(binary, config, env, ["change", "reconcile", start_ref])["data"]
        if changed_owner.get("status_matches") is not True or changed_owner.get("assignee_matches") is not False or changed_owner.get("matches") is not False:
            raise RuntimeError("reconciliation missed a changed owner in the correct status")
        state.assignee = {"key": "synthetic-owner", "name": "synthetic-owner"}

        review_workflow = cli(binary, config, env, ["metadata", "transitions", "APP-1"])["data"]
        review_edge = review_workflow["metadata"]["transitions"][0]
        if (
            review_workflow["project_id"],
            review_workflow["from_status_id"],
            review_edge["id"],
            review_edge["to"]["id"],
        ) != ("200", WORKING_STATUS_ID, "51", "50"):
            raise RuntimeError("review discovery returned the wrong policy edge")
        review_transition_id = review_edge["id"]

        missing_review_input = save_input(
            work,
            "review-without-merge-request.json",
            {"issue": "APP-1", "transition_id": review_transition_id},
        )
        with state.lock:
            transition_posts_before_missing_url = sum(
                request["method"] == "POST" and request["path"] == "/rest/api/2/issue/10001/transitions"
                for request in state.requests
            )
        missing_review = cli(
            binary,
            config,
            env,
            ["change", "plan", "--operation", "issue.transition", "--input", str(missing_review_input)],
            expected=7,
        )
        with state.lock:
            transition_posts_after_missing_url = sum(
                request["method"] == "POST" and request["path"] == "/rest/api/2/issue/10001/transitions"
                for request in state.requests
            )
            if transition_posts_after_missing_url != transition_posts_before_missing_url:
                raise RuntimeError("review transition without merge request URL was sent")
        if missing_review.get("error", {}).get("code") != "PRECONDITION_FAILED":
            raise RuntimeError("missing merge request URL did not return PRECONDITION_FAILED")

        review_input = save_input(
            work,
            "review.json",
            {"issue": "APP-1", "transition_id": review_transition_id, "merge_request_url": MERGE_REQUEST_URL},
        )
        review_ref = plan(binary, config, env, "issue.transition", review_input)
        state.assignee = {"key": "other", "name": "other"}
        old_request_count = len(state.requests)
        cli(binary, config, env, ["change", "apply", review_ref], expected=7)
        if any(req["method"] != "GET" for req in state.requests[old_request_count:]):
            raise RuntimeError("review was sent after ownership changed")
        state.assignee = {"key": "synthetic-owner", "name": "synthetic-owner"}
        review_ref = plan(binary, config, env, "issue.transition", review_input)
        shown_review = cli(binary, config, env, ["change", "show", review_ref])["data"]["plan"]["payload"]
        if shown_review["risk"] != "low" or shown_review["input"]["merge_request_url"] != MERGE_REQUEST_URL:
            raise RuntimeError("trusted review did not bind the MR URL")
        cli(binary, config, env, ["change", "apply", review_ref])
        if cli(binary, config, env, ["change", "reconcile", review_ref])["data"].get("observed_status_id") != "50":
            raise RuntimeError("review transition did not change the observed status to Code Review")

        state.status_id = WORKING_STATUS_ID
        state.issue_type_id = "101"
        second_review = plan(binary, config, env, "issue.transition", review_input)
        cli(binary, config, env, ["change", "apply", second_review])
        if cli(binary, config, env, ["change", "reconcile", second_review])["data"].get("observed_status_id") != "52":
            raise RuntimeError("second review route failed")
        state.issue_type_id = "100"

        # A trusted low plan must be directly applicable by a non-interactive
        # process. cli() always attaches /dev/null to stdin, so an accidental
        # prompt fails instead of being satisfied by the smoke runner.
        comment_input = save_input(work, "comment.json", {"issue": "APP-1", "body": HANDOFF_BODY, "format": "plain"})
        comment_ref = plan(binary, config, env, "comment.add", comment_input)
        comment_receipt = cli(binary, config, env, ["change", "apply", comment_ref])["data"]
        if cli(binary, config, env, ["change", "apply", comment_ref])["data"] != comment_receipt:
            raise RuntimeError("comment receipt changed on replay")
        comment_id = comment_receipt["result"]["comment_id"]
        comment_reconcile = cli(binary, config, env, ["change", "reconcile", comment_ref])["data"]
        if comment_reconcile["matching_comment_ids"] != [comment_id] or not comment_reconcile["complete"]:
            raise RuntimeError("comment reconciliation did not find the exact complete comment")

        with state.lock:
            state.status_id = "10"
        workflow = cli(binary, config, env, ["metadata", "transitions", "APP-1"])["data"]
        edge = workflow["metadata"]["transitions"][0]
        if (workflow["project_id"], workflow["from_status_id"], edge["id"], edge["to"]["id"]) != ("200", "10", "31", "20"):
            raise RuntimeError("transition discovery returned the wrong policy edge")
        transition_input = save_input(
            work,
            "transition.json",
            {
                "issue": "APP-1",
                "transition_id": edge["id"],
                "handoff": {
                    "environment": "isolated-smoke",
                    "version": "0.2.synthetic",
                    "deployment_url": "https://deploy.example.invalid/synthetic/42",
                    "comment": {"body": HANDOFF_BODY, "format": "plain"},
                },
            },
        )
        old_qa = plan(binary, config, env, "issue.transition", transition_input)
        old_policy = policy.read_text()
        new_policy = old_policy.replace('risk = "low"\nhandoff = true', 'risk = "medium"\nhandoff = true')
        assert new_policy != old_policy
        policy.write_text(new_policy)
        before_unsigned = len(state.requests)
        cli(binary, config, env, ["change", "apply", old_qa], expected=12)
        transition_ref = plan(binary, config, env, "issue.transition", transition_input)
        cli(binary, config, env, ["change", "apply", transition_ref], expected=12)
        if any(req["method"] != "GET" for req in state.requests[before_unsigned:]):
            raise RuntimeError("unsigned QA attempted a write")
        shown = cli(binary, config, env, ["change", "show", transition_ref])["data"]
        if not shown.get("comment_warning"):
            raise RuntimeError("missing warning for transition without a listed comment field")
        approve_medium(binary, config, env, transition_ref, expected_preview=b"Jira may change status without saving the comment")
        expected_handoff_payload = {
            "transition": {"id": "31"},
            "update": {"comment": [{"add": {"body": HANDOFF_BODY}}]},
        }
        with state.lock:
            writes_before_handoff = dict(state.writes)
            requests_before_handoff = len(state.requests)
        transition_receipt = cli(binary, config, env, ["change", "apply", transition_ref])["data"]
        if transition_receipt.get("result") != {"issue_id": "10001", "status_code": 204, "comment_id_provided": False}:
            raise RuntimeError("successful compound transition omitted its immutable receipt")
        with state.lock:
            successful_handoff_writes = [
                request for request in state.requests[requests_before_handoff:] if request["method"] != "GET"
            ]
            if state.writes != {
                "comment": writes_before_handoff["comment"],
                "update": writes_before_handoff["update"],
                "transition": writes_before_handoff["transition"] + 1,
            }:
                raise RuntimeError("successful inline QA handoff performed more than the transition write")
            if state.transition_payloads[writes_before_handoff["transition"]:] != [expected_handoff_payload]:
                raise RuntimeError(f"successful compound transition wire JSON changed: {state.transition_payloads!r}")
        if (
            len(successful_handoff_writes) != 1
            or successful_handoff_writes[0]["path"] != "/rest/api/2/issue/10001/transitions"
        ):
            raise RuntimeError("successful inline QA handoff did not use exactly one writing HTTP request")
        if cli(binary, config, env, ["change", "apply", transition_ref])["data"] != transition_receipt:
            raise RuntimeError("transition receipt changed on replay")
        successful_reconcile = cli(binary, config, env, ["change", "reconcile", transition_ref])["data"]
        if (
            successful_reconcile.get("state") != "applied"
            or successful_reconcile.get("matches") is not True
            or successful_reconcile.get("observed_status_id") != "20"
            or successful_reconcile.get("matching_comment_ids") != ["501"]
            or successful_reconcile.get("first_observed_comment_id") != "501"
            or successful_reconcile.get("receipt") != transition_receipt
        ):
            raise RuntimeError("successful compound transition did not preserve receipt and read evidence")

        with state.lock:
            state.deny_issue_read = True
        partial = cli(binary, config, env, ["change", "reconcile", transition_ref], expected=9)
        with state.lock:
            state.deny_issue_read = False
        if (
            partial["status"] != "partial"
            or partial["meta"]["complete"] is not False
            or partial["error"]["code"] != "PARTIAL_RESULT"
            or not partial["data"].get("status_read_error")
            or "matches" in partial["data"]
            or partial["data"].get("receipt") != transition_receipt
            or partial["data"].get("first_observed_comment_id") != "501"
        ):
            raise RuntimeError("failed status read did not preserve independent reconciliation evidence")

        # A 204 receipt and matching status alone do not confirm the QA handoff.
        with state.lock:
            hidden = state.comments.pop("501")
            before_check = dict(state.writes)
        missing = cli(binary, config, env, ["change", "reconcile", transition_ref])["data"]
        with state.lock:
            state.comments["501"] = hidden
            if state.writes != before_check:
                raise RuntimeError("reconciliation wrote to Jira")
        if (
            missing.get("status_matches") is not True
            or missing.get("matches") is not False
            or missing.get("comment_observation") != "no_match"
            or missing.get("receipt") != transition_receipt
        ):
            raise RuntimeError("a missing QA comment was not distinguished from a successful transition")

        # Reset only the synthetic fixture state and create a separate plan for
        # the ambiguous-response path. The first applied plan remains durable.
        with state.lock:
            state.status_id = "10"
        timeout_ref = plan(binary, config, env, "issue.transition", transition_input)
        approve_medium(binary, config, env, timeout_ref)
        with state.lock:
            writes_before_timeout = dict(state.writes)
            requests_before_timeout = len(state.requests)
            state.delay_next_transition_response = True
        lost_response = cli(
            binary,
            config,
            env,
            ["--deadline-seconds", "1", "change", "apply", timeout_ref],
            expected=10,
        )
        if lost_response.get("error", {}).get("code") != "WRITE_OUTCOME_UNKNOWN":
            raise RuntimeError("lost compound response did not return WRITE_OUTCOME_UNKNOWN")
        with state.lock:
            timeout_writes = [request for request in state.requests[requests_before_timeout:] if request["method"] != "GET"]
            if state.writes != {
                "comment": writes_before_timeout["comment"],
                "update": writes_before_timeout["update"],
                "transition": writes_before_timeout["transition"] + 1,
            }:
                raise RuntimeError("timed-out inline QA handoff performed more than the transition write")
            if state.transition_payloads[writes_before_timeout["transition"]:] != [expected_handoff_payload]:
                raise RuntimeError(f"timed-out compound transition wire JSON changed: {state.transition_payloads!r}")
        if len(timeout_writes) != 1 or timeout_writes[0]["path"] != "/rest/api/2/issue/10001/transitions":
            raise RuntimeError(f"timed-out inline QA handoff did not use exactly one writing HTTP request: {timeout_writes!r}")

        # Every cli() call is a fresh process. Applying the durable plan again
        # therefore exercises restart recovery and must preserve the unknown outcome
        # without a second POST.
        with state.lock:
            before_restart_apply = dict(state.writes)
            requests_before_restart_apply = len(state.requests)
        recovered = cli(binary, config, env, ["change", "apply", timeout_ref], expected=10)
        with state.lock:
            if (
                recovered.get("error", {}).get("code") != "WRITE_OUTCOME_UNKNOWN"
                or state.writes != before_restart_apply
                or len(state.requests) != requests_before_restart_apply
            ):
                raise RuntimeError("restarted apply resubmitted the QA handoff")
        transition_reconcile = cli(binary, config, env, ["change", "reconcile", timeout_ref])["data"]
        if (
            transition_reconcile.get("state") != "outcome_unknown"
            or transition_reconcile.get("observed_status_id") != "20"
            or transition_reconcile.get("matching_comment_ids") != ["502"]
            or transition_reconcile.get("first_observed_comment_id") != "502"
            or "receipt" in transition_reconcile
        ):
            raise RuntimeError("restart reconciliation did not report the observed status and new matching ID")

        # Switch only this allowlisted QA edge to the durable two-step mode.
        # The external transition input remains unchanged, while a new v3 plan
        # binds the comment-first execution order into the owner's signature.
        comment_first_policy = policy.read_text().replace(
            'risk = "medium"\nhandoff = true',
            'risk = "medium"\nhandoff = true\nhandoff_mode = "comment_first"',
        )
        if comment_first_policy == policy.read_text():
            raise RuntimeError("comment_first policy edge was not selected")
        policy.write_text(comment_first_policy)
        with state.lock:
            state.status_id = "10"
            state.assignee = {"key": "synthetic-owner", "name": "synthetic-owner"}
        comment_first_ref = plan(binary, config, env, "issue.transition", transition_input)
        comment_first_shown = cli(binary, config, env, ["change", "show", comment_first_ref])["data"]
        payload = comment_first_shown["plan"]["payload"]
        rules = payload.get("rules", [])
        if (
            payload.get("schema_version") != "jiractl.plan.v3"
            or not rules
            or rules[0].get("handoff_mode") != "comment_first"
            or payload.get("steps") != ["comment.add", "issue.transition"]
            or payload.get("input") != json.loads(transition_input.read_text())
        ):
            raise RuntimeError("comment_first was not fixed in a v3 plan")
        approve_medium(binary, config, env, comment_first_ref, expected_preview=b"comment_first")
        with state.lock:
            before_comment_first_writes = dict(state.writes)
            requests_before_comment_first = len(state.requests)
        comment_first_receipt = cli(binary, config, env, ["change", "apply", comment_first_ref])["data"]
        expected_comment_id = "503"
        for key, expected in {
            "handoff_mode": "comment_first",
            "comment_id": expected_comment_id,
            "comment_status_code": 201,
            "transition_status_code": 204,
        }.items():
            if comment_first_receipt.get(key) != expected:
                raise RuntimeError(f"comment_first receipt {key}={comment_first_receipt.get(key)!r}, expected {expected!r}")
        with state.lock:
            if state.writes != {
                "comment": before_comment_first_writes["comment"] + 1,
                "update": before_comment_first_writes["update"],
                "transition": before_comment_first_writes["transition"] + 1,
            }:
                raise RuntimeError(f"comment_first used the wrong write sequence: {state.writes!r}")
            if state.transition_payloads[-1] != {"transition": {"id": "31"}}:
                raise RuntimeError("comment_first transition retained the inline update.comment payload")
            comment_first_requests = state.requests[requests_before_comment_first:]
        post_comment = next(
            i
            for i, request in enumerate(comment_first_requests)
            if request["method"] == "POST" and request["path"] == "/rest/api/2/issue/10001/comment"
        )
        read_comment = next(
            i
            for i, request in enumerate(comment_first_requests)
            if request["method"] == "GET" and request["path"].endswith("/comment/" + expected_comment_id)
        )
        post_transition = next(
            i
            for i, request in enumerate(comment_first_requests)
            if request["method"] == "POST" and request["path"] == "/rest/api/2/issue/10001/transitions"
        )
        if not post_comment < read_comment < post_transition:
            raise RuntimeError("comment_first did not verify the comment before transitioning")
        comment_first_reconcile = cli(binary, config, env, ["change", "reconcile", comment_first_ref])["data"]
        if not all(comment_first_reconcile.get(key) is True for key in ("matches", "status_matches", "comment_verified")):
            raise RuntimeError(f"comment_first reconciliation is incomplete: {comment_first_reconcile!r}")
        with state.lock:
            before_comment_first_replay = dict(state.writes)
            requests_before_comment_first_replay = len(state.requests)
        if cli(binary, config, env, ["change", "apply", comment_first_ref])["data"] != comment_first_receipt:
            raise RuntimeError("comment_first receipt changed on replay")
        with state.lock:
            if state.writes != before_comment_first_replay or len(state.requests) != requests_before_comment_first_replay:
                raise RuntimeError("comment_first replay duplicated a Jira request")

        update_input = save_input(work, "update.json", {"issue": "APP-1", "fields": {"summary": "accepted synthetic summary"}})
        update_ref = plan(binary, config, env, "issue.update", update_input)
        approval_preview = approve_medium(
            binary,
            config,
            env,
            update_ref,
            expected_preview=b"initial synthetic summary",
        )
        if b"accepted synthetic summary" not in approval_preview:
            raise RuntimeError("protected summary approval omitted the new value")
        update_receipt = cli(binary, config, env, ["change", "apply", update_ref])["data"]
        if not update_receipt:
            raise RuntimeError("protected update did not return a receipt")
        if cli(binary, config, env, ["change", "reconcile", update_ref])["data"].get("matches") is not True:
            raise RuntimeError("protected summary reconciliation did not observe the exact value")

        update_input = save_input(work, "update.json", {"issue": "APP-1", "fields": {"description": "accepted synthetic description"}})
        description_ref = plan(binary, config, env, "issue.update", update_input)
        approve_medium(binary, config, env, description_ref)
        description_receipt = cli(binary, config, env, ["change", "apply", description_ref])["data"]
        before_repeat = dict(state.writes)
        if cli(binary, config, env, ["change", "apply", description_ref])["data"] != description_receipt or state.writes != before_repeat:
            raise RuntimeError("applied description was resubmitted")
        if cli(binary, config, env, ["change", "reconcile", description_ref])["data"].get("matches") is not True:
            raise RuntimeError("description reconciliation did not observe exact value")

        stale_input = save_input(work, "stale-update.json", {"issue": "APP-1", "fields": {"description": "must not overwrite"}})
        stale_ref = plan(binary, config, env, "issue.update", stale_input)
        approve_medium(binary, config, env, stale_ref)
        with state.lock:
            state.description = "third-party concurrent text"
            puts_before = state.writes["update"]
        stale = cli(binary, config, env, ["change", "apply", stale_ref], expected=7)
        with state.lock:
            if state.writes["update"] != puts_before or state.description != "third-party concurrent text":
                raise RuntimeError("stale description plan overwrote third-party text")
        if stale.get("error", {}).get("code") != "PRECONDITION_FAILED":
            raise RuntimeError("stale description did not return PRECONDITION_FAILED")

        with state.lock:
            expected_writes = {"comment": 2, "transition": 8, "update": 2}
            if state.writes != expected_writes:
                raise RuntimeError(f"unexpected write counts: {state.writes}")
            methods = [request["method"] for request in state.requests]
            summary["request_count"] = len(state.requests)
            summary["read_count"] = methods.count("GET")
            summary["write_counts"] = dict(state.writes)
        summary["operations"] = {
            "start_work": {
                "plan_refs": start_plan_refs,
                "observed_status_id": WORKING_STATUS_ID,
            },
            "review_without_merge_request": {"exit_code": 7, "post_sent": False},
            "review": {
                "plan_ref": review_ref,
                "merge_request_bound_in_low_plan": True,
                "merge_request_sent_to_jira": False,
                "observed_status_id": "50",
            },
            "description": {"plan_ref": description_ref, "repeat_sent": False, "reconciled": True},
            "stale_description": {"plan_ref": stale_ref, "exit_code": 7, "put_sent": False},
            "trusted_low_without_tty": {"plan_ref": comment_ref, "comment_id": comment_id, "reconciled": True},
            "inline_qa_handoff": {
                "plan_ref": transition_ref,
                "writing_http_requests": 1,
                "wire_json_exact": True,
                "initial_apply_exit_code": 0,
                "receipt_saved": True,
                "matching_comment_ids": ["501"],
                "observed_status_id": "20",
            },
            "inline_qa_lost_response": {
                "plan_ref": timeout_ref,
                "writing_http_requests": 1,
                "wire_json_exact": True,
                "initial_apply_exit_code": 10,
                "matching_comment_ids": ["502"],
                "observed_status_id": "20",
            },
            "comment_first_qa_handoff": {
                "plan_ref": comment_first_ref,
                "owner_signatures": 1,
                "comment_id": "503",
                "comment_verified_before_transition": True,
                "transition_has_inline_comment": False,
                "repeat_sent": False,
                "reconciled": True,
            },
            "protected_summary": {"plan_ref": update_ref, "owner_signatures": 1, "reconciled": True},
            "restart_recovery": {"plan_ref": timeout_ref, "repeat_sent": False, "reconciled": True},
        }
        summary["status"] = "passed"
        write_result(evidence_dir, summary)
        return 0
    except Exception as error:
        summary.update({"status": "failed", "error_type": type(error).__name__, "error": str(error)})
        write_result(evidence_dir, summary)
        raise
    finally:
        server.shutdown()
        server.server_close()
        server_thread.join(timeout=2)


def source_is_fresh(repo: pathlib.Path, binary: pathlib.Path) -> tuple[bool, str]:
    if not binary.is_file() or not os.access(binary, os.X_OK):
        return False, "write-preview binary is missing or not executable"
    candidates = [repo / "go.mod", repo / "go.sum"]
    for root in (repo / "cmd", repo / "internal", repo / "contracts"):
        if root.exists():
            candidates.extend(
                path
                for path in root.rglob("*")
                if path.is_file() and path.suffix in (".go", ".json") and not path.name.endswith("_test.go")
            )
    newest = max(candidates, key=lambda path: path.stat().st_mtime_ns)
    if binary.stat().st_mtime_ns < newest.stat().st_mtime_ns:
        return False, f"write-preview binary is older than {newest.relative_to(repo)}"
    return True, str(newest.relative_to(repo))


def run_outer(binary_argument: str) -> int:
    if sys.platform != "linux":
        print("BLOCKED: bubblewrap smoke requires Linux", file=sys.stderr)
        return 2
    script = pathlib.Path(__file__).resolve()
    repo = script.parents[2]
    binary = pathlib.Path(binary_argument)
    if not binary.is_absolute():
        binary = (repo / binary).resolve()
    evidence_dir = pathlib.Path(tempfile.mkdtemp(prefix="jiractl-write-preview-smoke-", dir="/tmp"))
    marker = evidence_dir / "sandbox-marker"
    marker.write_text(MARKER_TEXT, encoding="utf-8")
    marker.chmod(0o444)

    fresh, detail = source_is_fresh(repo, binary)
    if not fresh:
        result = {"status": "blocked", "reason": detail, "binary": str(binary), "evidence_dir": str(evidence_dir)}
        write_result(evidence_dir, result)
        print(json.dumps(result, ensure_ascii=False))
        return 2
    bwrap = shutil.which("bwrap")
    if not bwrap:
        result = {"status": "blocked", "reason": "bwrap is unavailable", "evidence_dir": str(evidence_dir)}
        write_result(evidence_dir, result)
        print(json.dumps(result, ensure_ascii=False))
        return 2

    command = [
        bwrap,
        "--unshare-all",
        "--uid",
        "0",
        "--gid",
        "0",
        "--die-with-parent",
        "--new-session",
        "--clearenv",
        "--ro-bind",
        "/usr",
        "/usr",
        "--symlink",
        "usr/bin",
        "/bin",
        "--symlink",
        "usr/lib",
        "/lib",
    ]
    if pathlib.Path("/usr/lib64").exists():
        command += ["--symlink", "usr/lib64", "/lib64"]
    command += [
        "--proc",
        "/proc",
        "--dev",
        "/dev",
        "--tmpfs",
        "/etc",
        "--dir",
        "/etc/jiractl",
        "--tmpfs",
        "/tmp",
        "--tmpfs",
        "/work",
        "--dir",
        "/state",
        "--dir",
        "/home",
        "--dir",
        "/home/smoke",
        "--dir",
        "/evidence",
        "--bind",
        str(evidence_dir),
        "/evidence",
        "--ro-bind",
        str(marker),
        "/sandbox-marker",
        "--ro-bind",
        str(script),
        "/runner.py",
        "--ro-bind",
        str(binary),
        "/jiractl",
        "--setenv",
        "PATH",
        "/usr/bin:/bin",
        "--setenv",
        "HOME",
        "/home/smoke",
        "--setenv",
        "JIRACTL_BWRAP_SMOKE",
        "isolated-v1",
        "--setenv",
        "PARENT_MNT_NS",
        namespace_id("mnt"),
        "--setenv",
        "PARENT_NET_NS",
        namespace_id("net"),
        "--setenv",
        "PARENT_USER_NS",
        namespace_id("user"),
        "--chdir",
        "/work",
        "/usr/bin/python3",
        "/runner.py",
        "--inner",
        "/jiractl",
        "/evidence",
    ]
    completed = subprocess.run(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180, check=False)
    result_path = evidence_dir / "result.json"
    if not result_path.exists():
        result = {
            "status": "blocked" if completed.returncode != 0 else "failed",
            "reason": "bwrap inner smoke produced no result",
            "bwrap_exit": completed.returncode,
            "binary_fresh_against": detail,
            "evidence_dir": str(evidence_dir),
        }
        write_result(evidence_dir, result)
    result = json.loads(result_path.read_text(encoding="utf-8"))
    result["evidence_dir"] = str(evidence_dir)
    result["bwrap_exit"] = completed.returncode
    result["binary_fresh_against"] = detail
    write_result(evidence_dir, result)
    print(json.dumps(result, ensure_ascii=False))
    if completed.returncode != 0 and completed.stderr:
        print(completed.stderr.decode("utf-8", "replace")[-4000:], file=sys.stderr)
    return completed.returncode


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--inner", action="store_true")
    parser.add_argument("binary", nargs="?", default="build/v0.2/jiractl")
    parser.add_argument("evidence", nargs="?")
    args = parser.parse_args()
    if args.inner:
        if not args.evidence:
            raise SystemExit("inner mode requires an evidence path")
        try:
            return run_inner(pathlib.Path(args.binary), pathlib.Path(args.evidence))
        except Exception as error:
            print(f"inner smoke failed: {type(error).__name__}: {error}", file=sys.stderr)
            return 1
    return run_outer(args.binary)


if __name__ == "__main__":
    raise SystemExit(main())
