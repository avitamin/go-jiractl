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
        self.description = "initial synthetic description"
        self.status_id = "12"
        self.comments: dict[str, str] = {}
        self.next_comment = 500
        self.requests: list[dict] = []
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
            description = self.state.description
            status_id = self.state.status_id
        status_names = {
            "10": "Ready",
            "11": "Reopened",
            "12": "Open",
            "13": "Backlog",
            "20": "Deployed",
            "40": "Working",
            "50": "Code Review",
        }
        return {
            "id": "10001",
            "key": "APP-1",
            "fields": {
                "project": {"id": "200"},
                "status": {"id": status_id, "name": status_names[status_id]},
                "description": description,
            },
        }

    def do_GET(self) -> None:  # noqa: N802
        body = b""
        self.record(body)
        if not self.authorized():
            return
        path = urllib.parse.urlsplit(self.path).path
        if path == "/rest/api/2/myself":
            self.send_json(200, {"key": "synthetic-owner"})
        elif path in ("/rest/api/2/issue/APP-1", "/rest/api/2/issue/10001"):
            self.send_json(200, self.issue())
        elif path in ("/rest/api/2/issue/APP-1/editmeta", "/rest/api/2/issue/10001/editmeta"):
            self.send_json(
                200,
                {
                    "fields": {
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
            if status_id in START_STATUS_IDS:
                transitions = [
                    {
                        "id": START_TRANSITION_ID,
                        "name": "Start Work",
                        "to": {"id": WORKING_STATUS_ID, "name": "Working"},
                        "fields": {},
                    }
                ]
            else:
                transitions = {
                    "10": [{"id": "31", "name": "Deploy", "to": {"id": "20", "name": "Deployed"}, "fields": {}}],
                    WORKING_STATUS_ID: [
                        {"id": "51", "name": "Code Review", "to": {"id": "50", "name": "Code Review"}, "fields": {}}
                    ],
                }.get(status_id, [])
            self.send_json(
                200,
                {"transitions": transitions},
            )
        elif path.startswith("/rest/api/2/issue/APP-1/comment/"):
            comment_id = path.rsplit("/", 1)[1]
            with self.state.lock:
                text = self.state.comments.get(comment_id)
            if text is None:
                self.send_json(404, {})
            else:
                self.send_json(200, {"id": comment_id, "body": text})
        elif path == "/rest/api/2/issue/10001/comment":
            with self.state.lock:
                comments = [{"id": key, "body": value} for key, value in sorted(self.state.comments.items())]
            self.send_json(200, {"comments": comments, "total": len(comments)})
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
                self.state.comments[comment_id] = payload["body"]
                self.state.writes["comment"] += 1
            self.send_json(201, {"id": comment_id})
        elif path == "/rest/api/2/issue/10001/transitions":
            with self.state.lock:
                status_id = self.state.status_id
            transition_id = payload.get("transition", {}).get("id")
            if status_id in START_STATUS_IDS and transition_id == START_TRANSITION_ID:
                target_status_id = WORKING_STATUS_ID
            else:
                target_status_id = {("10", "31"): "20", (WORKING_STATUS_ID, "51"): "50"}.get(
                    (status_id, transition_id)
                )
            if target_status_id is None or payload != {"transition": {"id": transition_id}}:
                self.send_json(400, {})
                return
            with self.state.lock:
                self.state.status_id = target_status_id
                self.state.writes["transition"] += 1
            self.send_empty(204)
        else:
            self.send_json(404, {})

    def do_PUT(self) -> None:  # noqa: N802
        body = self.read_body()
        self.record(body)
        if not self.authorized():
            return
        path = urllib.parse.urlsplit(self.path).path
        payload = json.loads(body)
        if path != "/rest/api/2/issue/10001" or set(payload) != {"fields"} or set(payload["fields"]) != {"description"}:
            self.send_json(400, {})
            return
        with self.state.lock:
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
    completed = subprocess.run(command, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=30, check=False)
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


def approve(
    binary: pathlib.Path,
    config: pathlib.Path,
    env: dict[str, str],
    plan_ref: str,
    medium: bool,
    expected_preview: bytes | None = None,
) -> None:
    responses = [(b"Type yes to approve: ", b"yes")]
    if medium:
        responses.append((b"Key passphrase: ", PASSPHRASE))
    preview = pty_command(
        [str(binary), "--config", str(config), "--profile", "smoke", "--format", "json", "change", "approve", plan_ref],
        env,
        responses,
    )
    if expected_preview is not None and expected_preview not in preview:
        raise RuntimeError("approval preview omitted required evidence")
    shown = cli(binary, config, env, ["change", "show", plan_ref])
    if shown["data"]["state"] != "approved":
        raise RuntimeError("approved plan did not persist approved state")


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
        'risk = "medium"\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "12"\n'
        'transition_id = "41"\n'
        'to_status_id = "40"\n'
        'risk = "medium"\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "13"\n'
        'transition_id = "41"\n'
        'to_status_id = "40"\n'
        'risk = "medium"\n'
        "handoff = false\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "40"\n'
        'transition_id = "51"\n'
        'to_status_id = "50"\n'
        'risk = "medium"\n'
        "handoff = false\n"
        "require_merge_request_url = true\n\n"
        "[[sites.projects.rules]]\n"
        'operation = "issue.transition"\n'
        'from_status_id = "10"\n'
        'transition_id = "31"\n'
        'to_status_id = "20"\n'
        'risk = "medium"\n'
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
        if edit["issue_id"] != "10001" or description["name"] != "Description" or "allowedValues" in description:
            raise RuntimeError("edit discovery lost target identity or field metadata")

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
            approve(binary, config, env, start_ref, medium=True)
            cli(binary, config, env, ["change", "apply", start_ref])
            start_reconcile = cli(binary, config, env, ["change", "reconcile", start_ref])["data"]
            if start_reconcile.get("observed_status_id") != WORKING_STATUS_ID:
                raise RuntimeError(f"start-work transition from {start_status_id} did not reach Working")
            start_plan_refs[start_status_id] = start_ref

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
        expected_review_preview = f'GitLab merge request reported by agent: "{MERGE_REQUEST_URL}"'.encode("utf-8")
        approve(binary, config, env, review_ref, medium=True, expected_preview=expected_review_preview)
        cli(binary, config, env, ["change", "apply", review_ref])
        if cli(binary, config, env, ["change", "reconcile", review_ref])["data"].get("observed_status_id") != "50":
            raise RuntimeError("review transition did not change the observed status to Code Review")

        with state.lock:
            state.status_id = "10"
        workflow = cli(binary, config, env, ["metadata", "transitions", "APP-1"])["data"]
        edge = workflow["metadata"]["transitions"][0]
        if (workflow["project_id"], workflow["from_status_id"], edge["id"], edge["to"]["id"]) != ("200", "10", "31", "20"):
            raise RuntimeError("transition discovery returned the wrong policy edge")
        summary["metadata_discovery"] = True
        comment_input = save_input(work, "comment.json", {"issue": "APP-1", "body": HANDOFF_BODY, "format": "plain"})
        comment_ref = plan(binary, config, env, "comment.add", comment_input)
        approve(binary, config, env, comment_ref, medium=False)
        comment_receipt = cli(binary, config, env, ["change", "apply", comment_ref])["data"]
        comment_id = comment_receipt["result"]["comment_id"]
        before_repeat = dict(state.writes)
        repeated_comment = cli(binary, config, env, ["change", "apply", comment_ref])["data"]
        if repeated_comment != comment_receipt or state.writes != before_repeat:
            raise RuntimeError("applied comment was resubmitted")
        comment_reconcile = cli(binary, config, env, ["change", "reconcile", comment_ref])["data"]
        if comment_reconcile["matching_comment_ids"] != [comment_id] or not comment_reconcile["complete"]:
            raise RuntimeError("comment reconciliation did not find the exact complete comment")

        transition_input = save_input(
            work,
            "transition.json",
            {
                "issue": "APP-1",
                "transition_id": edge["id"],
                "handoff": {
                    "comment_plan_ref": comment_ref,
                    "comment_id": comment_id,
                    "environment": "isolated-smoke",
                    "version": "0.2.synthetic",
                    "deployment_url": "https://deploy.example.invalid/synthetic/42",
                },
            },
        )
        transition_ref = plan(binary, config, env, "issue.transition", transition_input)
        approve(binary, config, env, transition_ref, medium=True)
        transition_receipt = cli(binary, config, env, ["change", "apply", transition_ref])["data"]
        before_repeat = dict(state.writes)
        if cli(binary, config, env, ["change", "apply", transition_ref])["data"] != transition_receipt or state.writes != before_repeat:
            raise RuntimeError("applied transition was resubmitted")
        transition_reconcile = cli(binary, config, env, ["change", "reconcile", transition_ref])["data"]
        if transition_reconcile.get("matches") is not True or transition_reconcile.get("observed_status_id") != "20":
            raise RuntimeError("transition reconciliation did not observe target status")

        update_input = save_input(work, "update.json", {"issue": "APP-1", "fields": {"description": "accepted synthetic description"}})
        update_ref = plan(binary, config, env, "issue.update", update_input)
        approve(binary, config, env, update_ref, medium=True)
        update_receipt = cli(binary, config, env, ["change", "apply", update_ref])["data"]
        before_repeat = dict(state.writes)
        if cli(binary, config, env, ["change", "apply", update_ref])["data"] != update_receipt or state.writes != before_repeat:
            raise RuntimeError("applied description was resubmitted")
        if cli(binary, config, env, ["change", "reconcile", update_ref])["data"].get("matches") is not True:
            raise RuntimeError("description reconciliation did not observe exact value")

        stale_input = save_input(work, "stale-update.json", {"issue": "APP-1", "fields": {"description": "must not overwrite"}})
        stale_ref = plan(binary, config, env, "issue.update", stale_input)
        approve(binary, config, env, stale_ref, medium=True)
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
            expected_writes = {"comment": 1, "transition": 5, "update": 1}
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
                "merge_request_visible_at_approval": True,
                "merge_request_sent_to_jira": False,
                "observed_status_id": "50",
            },
            "comment": {"plan_ref": comment_ref, "comment_id": comment_id, "repeat_sent": False, "reconciled": True},
            "transition": {"plan_ref": transition_ref, "repeat_sent": False, "reconciled": True},
            "description": {"plan_ref": update_ref, "repeat_sent": False, "reconciled": True},
            "stale_description": {"plan_ref": stale_ref, "exit_code": 7, "put_sent": False, "third_party_preserved": True},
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
