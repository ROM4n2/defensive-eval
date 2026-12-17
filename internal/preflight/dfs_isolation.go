package preflight

// DFSCLIDaemonScript returns the root-only Unix-domain-socket daemon script
// installed at /usr/local/sbin/dfs-cli-daemon (mode 0700).
//
// The daemon eagerly imports all dfs_cli modules as root from /opt/dfs-cli (mode 0700),
// atomically publishes /run/dfs-cli/sock, and forks per accepted connection in a
// single-threaded accept loop (supporting nested/concurrent dfs-cli calls without
// deadlock or multithreaded-fork UB). Each child permanently drops privileges to the
// non-root "node" user (setgid, setgroups([]), setuid), verifies the drop, and THEN
// sets PR_SET_DUMPABLE=0 (fail-closed) before parsing client JSON or running dfs_cli.
func DFSCLIDaemonScript() string {
	return `#!/usr/bin/env python3
import base64
import contextlib
import ctypes
import importlib
import json
import os
import pkgutil
import pwd
import signal
import socket
import sys
import tempfile

SOCK_DIR = "/run/dfs-cli"
SOCK_TMP = "/run/dfs-cli/sock.tmp"
SOCK_PATH = "/run/dfs-cli/sock"
PR_SET_DUMPABLE = 4

os.chdir("/")
sys.path.insert(0, "/opt/dfs-cli")
import dfs_cli
import dfs_cli.main

for _mod in pkgutil.walk_packages(dfs_cli.__path__, "dfs_cli."):
    importlib.import_module(_mod.name)

_pw = pwd.getpwnam("node")
NODE_UID = _pw.pw_uid
NODE_GID = _pw.pw_gid
NODE_HOME = _pw.pw_dir or "/home/node"

_libc = ctypes.CDLL(None, use_errno=True)
_libc.prctl.argtypes = [ctypes.c_int, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong]
_libc.prctl.restype = ctypes.c_int

_SAFE_ENV_KEYS = {
    "PATH", "PYTHONPATH", "PYTHONNOUSERSITE", "PYTHONIOENCODING", "PYTHONUTF8",
    "TERM", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR", "NO_COLOR", "FORCE_COLOR",
    "CI", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "PYTEST_ADDOPTS",
}


def _sanitize_env(raw_env):
    clean = {}
    if isinstance(raw_env, dict):
        for k, v in raw_env.items():
            if not isinstance(k, str) or not isinstance(v, str):
                continue
            if k in _SAFE_ENV_KEYS or k.startswith(("GIT_", "LC_", "PYTEST_")):
                clean[k] = v
    clean.setdefault("PATH", os.environ.get("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"))
    clean["HOME"] = NODE_HOME
    clean["USER"] = "node"
    clean["LOGNAME"] = "node"
    return clean


def _read_all(conn, limit=2 * 1024 * 1024):
    chunks = []
    total = 0
    while True:
        chunk = conn.recv(65536)
        if not chunk:
            break
        total += len(chunk)
        if total > limit:
            raise ValueError("request exceeds size limit")
        chunks.append(chunk)
    return b"".join(chunks)


def _drop_privileges_or_die():
    os.setgid(NODE_GID)
    os.setgroups([])
    os.setuid(NODE_UID)
    if (
        os.getuid() != NODE_UID
        or os.geteuid() != NODE_UID
        or os.getgid() != NODE_GID
        or os.getegid() != NODE_GID
        or os.getgroups() != []
    ):
        os._exit(126)
    # Set PR_SET_DUMPABLE=0 AFTER setuid() because Linux resets mm->dumpable on setuid().
    if _libc.prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) != 0:
        os._exit(126)


def _serve_in_child(conn, srv_sock):
    try:
        signal.signal(signal.SIGTERM, signal.SIG_DFL)
        signal.signal(signal.SIGINT, signal.SIG_DFL)
        with contextlib.suppress(Exception):
            srv_sock.close()
        os.set_inheritable(conn.fileno(), False)
        conn.settimeout(30.0)
        _drop_privileges_or_die()

        raw = _read_all(conn)
        req = json.loads(raw.decode("utf-8"))
        argv = req.get("argv")
        cwd = req.get("cwd")
        if not isinstance(argv, list) or not all(isinstance(x, str) for x in argv):
            resp = {"returncode": 2, "stdout": "", "stderr": "invalid argv\n"}
        elif not isinstance(cwd, str) or not os.path.isdir(cwd):
            resp = {"returncode": 2, "stdout": "", "stderr": f"invalid cwd: {cwd!r}\n"}
        else:
            env_dict = _sanitize_env(req.get("env"))
            stdin_bytes = b""
            stdin_b64 = req.get("stdin_b64")
            if isinstance(stdin_b64, str) and stdin_b64:
                stdin_bytes = base64.b64decode(stdin_b64.encode("ascii"))

            in_file = tempfile.TemporaryFile(mode="w+b")
            out_file = tempfile.TemporaryFile(mode="w+b")
            err_file = tempfile.TemporaryFile(mode="w+b")
            try:
                if stdin_bytes:
                    in_file.write(stdin_bytes)
                    in_file.flush()
                    in_file.seek(0)
                os.dup2(in_file.fileno(), 0)
                os.dup2(out_file.fileno(), 1)
                os.dup2(err_file.fileno(), 2)
                in_file.close()

                os.environ.clear()
                os.environ.update(env_dict)
                os.chdir(cwd)
                sys.argv = ["/usr/local/bin/dfs-cli", *argv]

                rc = 0
                try:
                    res = dfs_cli.main.main(argv)
                    rc = int(res) if isinstance(res, int) else 0
                except SystemExit as exc:
                    code = exc.code
                    if code is None:
                        rc = 0
                    elif isinstance(code, int):
                        rc = code
                    else:
                        sys.stderr.write(str(code) + "\n")
                        rc = 1
                except Exception as exc:
                    sys.stderr.write(f"[dfs-cli-daemon] internal error: {exc}\n")
                    rc = 1
                sys.stdout.flush()
                sys.stderr.flush()

                out_file.seek(0)
                err_file.seek(0)
                resp = {
                    "returncode": rc & 0xFF,
                    "stdout": out_file.read().decode("utf-8", errors="replace"),
                    "stderr": err_file.read().decode("utf-8", errors="replace"),
                }
            finally:
                with contextlib.suppress(Exception):
                    out_file.close()
                with contextlib.suppress(Exception):
                    err_file.close()

        conn.sendall(json.dumps(resp).encode("utf-8"))
        with contextlib.suppress(Exception):
            conn.close()
        os._exit(0)
    except BaseException as exc:
        with contextlib.suppress(Exception):
            conn.sendall(json.dumps({"returncode": 1, "stdout": "", "stderr": f"daemon error: {exc}\n"}).encode("utf-8"))
            conn.close()
        os._exit(1)


def _reap(active_pids):
    while True:
        try:
            pid, _ = os.waitpid(-1, os.WNOHANG)
        except ChildProcessError:
            break
        if pid == 0:
            break
        active_pids.discard(pid)


def main():
    os.makedirs(SOCK_DIR, exist_ok=True)
    os.chmod(SOCK_DIR, 0o755)
    for p in (SOCK_TMP, SOCK_PATH):
        with contextlib.suppress(FileNotFoundError):
            os.unlink(p)

    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    srv.bind(SOCK_TMP)
    os.chmod(SOCK_TMP, 0o666)
    srv.listen(32)
    os.replace(SOCK_TMP, SOCK_PATH)

    active_pids = set()
    stop = False

    def _on_term(_signum, _frame):
        nonlocal stop
        stop = True
        with contextlib.suppress(Exception):
            srv.close()

    signal.signal(signal.SIGTERM, _on_term)
    signal.signal(signal.SIGINT, _on_term)

    while not stop:
        _reap(active_pids)
        try:
            conn, _ = srv.accept()
        except OSError:
            break
        sys.stdout.flush()
        sys.stderr.flush()
        pid = os.fork()
        if pid == 0:
            _serve_in_child(conn, srv)
        conn.close()
        active_pids.add(pid)
        _reap(active_pids)

    for pid in list(active_pids):
        with contextlib.suppress(ProcessLookupError):
            os.kill(pid, signal.SIGTERM)
    for pid in list(active_pids):
        with contextlib.suppress(ChildProcessError):
            os.waitpid(pid, 0)
    with contextlib.suppress(FileNotFoundError):
        os.unlink(SOCK_PATH)


if __name__ == "__main__":
    main()
`
}

// DFSCLIClientScript returns the unprivileged /usr/local/bin/dfs-cli client shim
// (mode 0755) that forwards invocations over /run/dfs-cli/sock without exposing any
// dfs_cli source code on disk.
func DFSCLIClientScript() string {
	return `#!/usr/bin/env python3
import base64
import json
import os
import select
import socket
import stat
import sys

SOCK_PATH = "/run/dfs-cli/sock"
MAX_STDIN_BYTES = 512 * 1024


def _read_bounded_stdin():
    try:
        if sys.stdin is None or sys.stdin.isatty():
            return ""
        fd = sys.stdin.fileno()
        mode = os.fstat(fd).st_mode
        chunks = []
        total = 0
        if stat.S_ISREG(mode):
            while total < MAX_STDIN_BYTES:
                chunk = os.read(fd, min(65536, MAX_STDIN_BYTES - total))
                if not chunk:
                    break
                chunks.append(chunk)
                total += len(chunk)
        elif stat.S_ISFIFO(mode) or stat.S_ISSOCK(mode):
            timeout = 0.02
            while total < MAX_STDIN_BYTES:
                ready, _, _ = select.select([fd], [], [], timeout)
                if not ready:
                    break
                chunk = os.read(fd, min(65536, MAX_STDIN_BYTES - total))
                if not chunk:
                    break
                chunks.append(chunk)
                total += len(chunk)
                timeout = 0.0
        else:
            return ""
        if not chunks:
            return ""
        return base64.b64encode(b"".join(chunks)).decode("ascii")
    except Exception:
        return ""


def main():
    payload = json.dumps({
        "argv": sys.argv[1:],
        "cwd": os.getcwd(),
        "env": dict(os.environ),
        "stdin_b64": _read_bounded_stdin(),
    }).encode("utf-8")
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        sock.connect(SOCK_PATH)
        sock.sendall(payload)
        sock.shutdown(socket.SHUT_WR)
        chunks = []
        while True:
            chunk = sock.recv(65536)
            if not chunk:
                break
            chunks.append(chunk)
    except OSError as exc:
        sys.stderr.write(f"dfs-cli daemon unavailable: {exc}\n")
        return 1
    finally:
        sock.close()
    try:
        resp = json.loads(b"".join(chunks).decode("utf-8"))
    except Exception as exc:
        sys.stderr.write(f"dfs-cli daemon invalid response: {exc}\n")
        return 1
    if resp.get("stdout"):
        sys.stdout.write(resp["stdout"])
    if resp.get("stderr"):
        sys.stderr.write(resp["stderr"])
    return int(resp.get("returncode", 1))


if __name__ == "__main__":
    raise SystemExit(main())
`
}
