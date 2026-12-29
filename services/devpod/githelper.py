"""git-helper of a dev pod (port 8081): the only container that sees the credential.

POST /clone, /protect, /push, /patch and /git, each answering 200 with a JSON object
that has "ok" and, when ok is false, "error" with a sentence the caller can act on.
Standard library only.

Safety rules of this program:
- The agent controls /workspace, including .git/config and .git/hooks. Every git
  command that reads /workspace therefore runs as the work user (uid 1000) with an
  environment that holds no credential.
- The credential is used in two places only: the clone into the still empty
  /workspace, and the push, which runs in a private repository of this container
  that received the branch as a bundle. It is passed as a one-off http.extraHeader
  through the environment and is never written to a config file.
"""

import base64
import contextlib
import contextvars
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
from collections.abc import Callable, Sequence
from urllib.parse import urlsplit

from podhttp import JsonObject, RefusalError, required_env, required_int_env, serve, take_token, text_list

WORKSPACE = os.path.realpath(required_env("DEVPOD_WORKSPACE"))
CREDENTIAL_FILE = required_env("DEVPOD_CREDENTIAL_FILE")
STATE_DIR = required_env("GITHELPER_STATE_DIR")
HELPER_HOME = required_env("GITHELPER_HOME")
PATH = required_env("PATH")
WORK_UID = required_int_env("GITHELPER_WORK_UID")
GUARD_UID = required_int_env("GITHELPER_GUARD_UID")
WORK_GID = required_int_env("GITHELPER_WORK_GID")
GIT_TIMEOUT = required_int_env("GITHELPER_GIT_TIMEOUT_SECONDS")
VIEW_LIMIT = required_int_env("GITHELPER_VIEW_LIMIT")
READ_ONLY = ("log", "diff", "show", "ls-files", "rev-parse")
DEFAULT_AUTHOR = ("Agent", "agent@opensoftwarefactory.local")

_can_demote: bool | None = None
_checkout: contextvars.ContextVar[str] = contextvars.ContextVar("githelper_checkout", default="default")


def select_checkout(body: JsonObject) -> str:
    """Select a safe checkout for this request and return its logical alias."""
    try:
        value = body["checkout"]
    except KeyError:
        value = "default"
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,99}", value):
        raise RefusalError("The field checkout must be a safe logical name.")
    _checkout.set(value)
    return value


def workspace() -> str:
    """Filesystem root for the selected logical checkout."""
    alias = _checkout.get()
    return WORKSPACE if alias == "default" else os.path.join(WORKSPACE, alias)


def state_file() -> str:
    """Private state file for the selected logical checkout."""
    alias = _checkout.get()
    return os.path.join(STATE_DIR, "state.json" if alias == "default" else f"state-{alias}.json")


# ---------------------------------------------------------------- running git


def can_demote() -> bool:
    """True when this process is root and may start a process as the work user."""
    global _can_demote
    if _can_demote is None:
        if os.geteuid() != 0:
            _can_demote = False
        else:
            try:
                subprocess.run(
                    ["git", "--version"],
                    user=WORK_UID,
                    group=WORK_UID,
                    extra_groups=[],
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    check=True,
                )
                _can_demote = True
            except (PermissionError, subprocess.SubprocessError, OSError):
                _can_demote = False
    return _can_demote


def git_bytes(args: Sequence[str], cwd: str, as_work: bool, config: Sequence[tuple[str, str]], timeout: int) -> tuple[int, bytes, str]:
    """Run git. Returns (exit code, stdout as bytes, stderr). `config` is a list of (key, value)."""
    pairs = [("safe.directory", "*")] + list(config)
    env = {
        "PATH": PATH,
        "HOME": HELPER_HOME,
        "LANG": "C.UTF-8",
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_PAGER": "cat",
        "GIT_ASKPASS": "true",
        "GIT_ALLOW_PROTOCOL": "http:https:file",
        "GIT_CONFIG_GLOBAL": "/dev/null",
    }
    user: int | None = None
    extra_groups: list[int] | None = None
    if as_work and os.geteuid() == 0:
        if can_demote():
            user, extra_groups = WORK_UID, []
        else:
            # Root without the right to change user: at least never run code from the repository.
            pairs += [("core.hooksPath", "/dev/null"), ("core.fsmonitor", "false")]
    env["GIT_CONFIG_COUNT"] = str(len(pairs))
    for index, (key, value) in enumerate(pairs):
        env[f"GIT_CONFIG_KEY_{index}"] = key
        env[f"GIT_CONFIG_VALUE_{index}"] = value
    try:
        done = subprocess.run(
            ["git", "--no-pager", *args],
            cwd=cwd,
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=timeout,
            user=user,
            group=user,
            extra_groups=extra_groups,
        )
    except subprocess.TimeoutExpired as error:
        raise RefusalError(f"git {args[0]} took longer than {timeout} seconds and was stopped.") from error
    return done.returncode, done.stdout, done.stderr.decode("utf-8", errors="replace")


def git_with_config(args: Sequence[str], cwd: str, as_work: bool, config: Sequence[tuple[str, str]]) -> tuple[int, str, str]:
    """Run git with explicit `-c` pairs. Returns (exit code, stdout, stderr)."""
    code, out, err = git_bytes(args, cwd, as_work, config, GIT_TIMEOUT)
    return code, out.decode("utf-8", errors="replace"), err


def git(args: Sequence[str], cwd: str, as_work: bool) -> tuple[int, str, str]:
    """Run git without extra `-c` config pairs. Returns (exit code, stdout, stderr)."""
    return git_with_config(args, cwd, as_work, ())


def credential(path: str) -> str:
    """The token of the mounted credential, or '' when the repository has none."""
    credential_file = CREDENTIAL_FILE if path == "" else path
    try:
        with open(credential_file, encoding="utf-8") as handle:
            return handle.read().strip()
    except (FileNotFoundError, NotADirectoryError, IsADirectoryError):
        return ""


def auth(url: str, token_override: str, credential_path: str) -> tuple[list[tuple[str, str]], list[str]]:
    """Config pairs that send the credential to the host of `url` only, and the texts to hide."""
    override = token_override.strip()
    token = override if override else credential(credential_path)
    parts = urlsplit(url)
    if not token or parts.scheme not in ("http", "https"):
        return [], []
    # GitHub/GitLab/Gitea accept an arbitrary Git username with the token as password.
    # Bitbucket API tokens need the account email as username, represented as "user:token"
    # in the write-only credential. Azure PATs work with the default username.
    username, password = token.split(":", 1) if ":" in token else ("x-access-token", token)
    basic = base64.b64encode((username + ":" + password).encode("utf-8")).decode("ascii")
    key = f"http.{parts.scheme}://{parts.netloc}/.extraHeader"
    return [(key, "Authorization: Basic " + basic)], [token, basic]


def scrub(text: str, secrets: Sequence[str]) -> str:
    """Replace every secret in `text` with ***."""
    for secret in secrets:
        if secret:
            text = text.replace(secret, "***")
    return text


def last_line(text: str) -> str:
    """The last line of `text` that is not empty."""
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    return lines[-1] if lines else "git gave no message"


# ---------------------------------------------------------------- checks on input


def text_field(body: JsonObject, name: str, required: bool) -> str:
    """The text of the field `name`; '' when an optional field is missing."""
    value = body.get(name)
    if value is None or value == "":
        if required:
            raise RefusalError(f"The field {name} is required.")
        return ""
    if not isinstance(value, str):
        raise RefusalError(f"The field {name} must be text.")
    return value


def check_branch(name: str, field: str) -> str:
    """Return `name` when it is a valid branch name, or refuse."""
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._/-]*", name) or ".." in name or "//" in name or name.endswith(("/", ".", ".lock")):
        raise RefusalError(f"{field} {name!r} is not a valid branch name. Use letters, digits, '.', '_', '-' and '/'.")
    return name


def check_url(url: str) -> str:
    """Return `url` when it is a supported repository URL without a credential, or refuse."""
    parts = urlsplit(url)
    if url.startswith("-") or any(ch.isspace() for ch in url):
        raise RefusalError(f"The repository URL {url!r} is not valid.")
    if parts.scheme in ("http", "https"):
        if "@" in parts.netloc:
            raise RefusalError(
                "The repository URL contains a user name or token. "
                "Remove it from the URL and store the token as the repository's credential."
            )
        return url
    if parts.scheme == "file" or (parts.scheme == "" and url.startswith("/")):
        return url
    raise RefusalError(f"The repository URL {url!r} is not supported. Use an http or https URL.")


def check_revision(value: str, field: str) -> str:
    """Return `value` when it can be passed to git as a commit or branch, or refuse."""
    if value.startswith("-") or any(ch.isspace() or ord(ch) < 32 for ch in value):
        raise RefusalError(f"{field} {value!r} is not a valid commit or branch.")
    return value


def check_commit_hash(value: str, field: str) -> str:
    """Return normalized lowercase commit hash when `value` is 7-64 hex digits, or refuse."""
    cleaned = value.strip().lower()
    if not re.fullmatch(r"[0-9a-f]{7,64}", cleaned):
        raise RefusalError(f"{field} {value!r} must be a 7-64 character hexadecimal commit hash.")
    return cleaned


# ---------------------------------------------------------------- state of this pod


def load_state() -> JsonObject:
    """The state the clone saved for this pod; empty when there is none."""
    try:
        with open(state_file(), encoding="utf-8") as handle:
            state: JsonObject = json.load(handle)
    except (FileNotFoundError, ValueError):
        return {}
    return state


def save_state(state: JsonObject) -> None:
    """Store the state of this pod where only the git-helper can read it."""
    os.makedirs(STATE_DIR, mode=0o700, exist_ok=True)
    with open(state_file(), "w", encoding="utf-8") as handle:
        json.dump(state, handle)


def has_clone() -> bool:
    """True when the workspace holds a repository."""
    return os.path.exists(os.path.join(workspace(), ".git"))


def need_clone() -> None:
    """Refuse when the workspace holds no repository."""
    if not has_clone():
        raise RefusalError("The pod has no clone yet. The repository must be cloned first.")


def give_to_work_user(path: str) -> None:
    """Make `path` and everything below it owned by the work user (only root can)."""
    if os.geteuid() != 0:
        return
    os.lchown(path, WORK_UID, WORK_UID)
    for folder, folders, files in os.walk(path):
        for name in folders + files:
            os.lchown(os.path.join(folder, name), WORK_UID, WORK_UID)


def empty_workspace() -> None:
    """Delete everything in the workspace after a failed clone."""
    for name in os.listdir(workspace()):
        target = os.path.join(workspace(), name)
        if os.path.isdir(target) and not os.path.islink(target):
            shutil.rmtree(target, ignore_errors=True)
        else:
            with contextlib.suppress(OSError):
                os.unlink(target)


# ---------------------------------------------------------------- /clone


def resolve_source_commit(source: str, source_commit: str, target_ref: str) -> tuple[str | None, str | None]:
    """Resolve `source_commit` to a commit SHA and verify it belongs to `target_ref`."""
    code, resolved_out, _ = git(["rev-parse", "--verify", "--quiet", f"{source_commit}^{{commit}}"], workspace(), as_work=True)
    resolved = resolved_out.strip()
    if code != 0 or not resolved:
        return None, f"The source_commit {source_commit!r} was not found as a commit in the repository."
    code, _, _ = git(["merge-base", "--is-ancestor", resolved, target_ref], workspace(), as_work=True)
    if code != 0:
        return None, f"Commit {resolved} is not an ancestor of source branch {source!r}."
    return resolved, None


def existing_clone_result(url: str, source: str, source_commit: str, work: str, read_only: bool, pr_number: int) -> JsonObject:
    """Return existing start_commit if the cloned repository matches, else refuse."""
    state = load_state()
    code, head, _ = git(["rev-parse", "HEAD"], workspace(), as_work=True)
    raw_state_ro = state.get("read_only")
    raw_state_pr = state.get("pr_number")
    raw_state_commit = state.get("source_commit")
    state_ro = bool(raw_state_ro) if raw_state_ro is not None else False
    state_pr = int(raw_state_pr) if raw_state_pr is not None else 0
    state_commit = raw_state_commit if isinstance(raw_state_commit, str) else ""
    same_repo = (
        state.get("url") == url
        and state.get("source_branch") == source
        and state.get("work_branch") == work
        and state_ro == read_only
        and state_pr == pr_number
    )
    if same_repo and state_commit == source_commit and code == 0:
        return {
            "ok": True,
            "start_commit": state.get("start_commit") or head.strip(),
            "output": f"The repository is already cloned and on the work branch {work}.",
        }
    raise RefusalError("The pod already holds a clone of another repository, source commit, or work branch. Use a new pod.")


def work_branch_checkout(
    work: str, source: str, resolved_commit: str | None, read_only: bool, pr_ref: str
) -> tuple[list[str], bool, str | None]:
    """Return `(checkout_args, existed, error_message)` for checking out `work`."""
    if pr_ref:
        target = resolved_commit if resolved_commit else pr_ref
        return ["checkout", "-B", work, target], False, None
    if read_only and work == source:
        if resolved_commit:
            return ["checkout", "-B", work, resolved_commit], False, None
        return ["checkout", work], False, None
    code, _, _ = git(["rev-parse", "--verify", "--quiet", f"refs/remotes/origin/{work}^{{commit}}"], workspace(), as_work=True)
    existed = code == 0
    if existed and resolved_commit:
        anc_code, _, _ = git(["merge-base", "--is-ancestor", resolved_commit, f"refs/remotes/origin/{work}"], workspace(), as_work=True)
        if anc_code != 0:
            return [], True, f"Existing work branch {work!r} does not contain source_commit {resolved_commit}."
    if existed:
        return ["checkout", "-b", work, "--track", "origin/" + work], True, None
    if resolved_commit:
        return ["checkout", "-b", work, resolved_commit], False, None
    return ["checkout", "-b", work], False, None


def finish_clone(
    url: str,
    source: str,
    source_commit: str,
    work: str,
    name: str,
    email: str,
    output: str,
    read_only: bool,
    pr_number: int,
    pr_ref: str,
) -> JsonObject:
    """Resolve optional `source_commit`, switch to `work`, configure author, and save state."""
    resolved_commit: str | None = None
    if source_commit:
        resolved_commit, commit_err = resolve_source_commit(source, source_commit, pr_ref or "HEAD")
        if commit_err:
            empty_workspace()
            return {"ok": False, "error": commit_err, "output": output}

    checkout, existed, branch_err = work_branch_checkout(work, source, resolved_commit, read_only=read_only, pr_ref=pr_ref)
    if branch_err:
        empty_workspace()
        return {"ok": False, "error": branch_err, "output": output}
    for step in (checkout, ["config", "user.name", name], ["config", "user.email", email]):
        code, out, err = git(step, workspace(), as_work=True)
        output += out + err
        if code != 0:
            empty_workspace()
            return {"ok": False, "error": f"The clone worked, but git {step[0]} failed: {last_line(out + err)}", "output": output}
    code, head, err = git(["rev-parse", "HEAD"], workspace(), as_work=True)
    if code != 0:
        empty_workspace()
        return {"ok": False, "error": f"The clone has no commit: {last_line(err)}", "output": output}
    start = head.strip()
    state: JsonObject = {
        "url": url,
        "source_branch": source,
        "source_commit": source_commit,
        "work_branch": work,
        "start_commit": start,
        "read_only": read_only,
    }
    if pr_number > 0:
        state["pr_number"] = pr_number
    save_state(state)
    return {"ok": True, "start_commit": start, "output": output, "work_branch": work, "work_branch_existed": existed}


def optional_bool(body: JsonObject, key: str) -> bool:
    """Read an optional boolean field from `body`, returning False when absent."""
    value = body.get(key)
    if value is None:
        return False
    if not isinstance(value, bool):
        raise RefusalError(f"The field {key} must be true or false.")
    return value


def optional_nonneg_int(body: JsonObject, key: str) -> int:
    """Read an optional non-negative integer field from `body`, returning 0 when absent."""
    value = body.get(key)
    if value is None:
        return 0
    if not isinstance(value, int) or isinstance(value, bool) or value < 0:
        raise RefusalError(f"The field {key} must be a non-negative integer.")
    return value


def clone(body: JsonObject) -> JsonObject:
    """Clone the repository into the empty workspace and switch to the work branch."""
    checkout = select_checkout(body)
    url = check_url(text_field(body, "url", True))
    source = check_branch(text_field(body, "source_branch", True), "source_branch")
    raw_ro = optional_bool(body, "read_only")
    raw_pr = optional_nonneg_int(body, "pr_number")
    work_raw = text_field(body, "work_branch", required=not raw_ro)
    work = check_branch(work_raw, "work_branch") if work_raw else source
    raw_commit = text_field(body, "source_commit", required=False)
    source_commit = check_commit_hash(raw_commit, "source_commit") if raw_commit.strip() else ""
    raw_name = text_field(body, "author_name", required=False)
    raw_email = text_field(body, "author_email", required=False)
    name = raw_name if raw_name else DEFAULT_AUTHOR[0]
    email = raw_email if raw_email else DEFAULT_AUTHOR[1]
    if not raw_ro and work == source:
        raise RefusalError(f"The work branch {work!r} is the same as the source branch. Choose another name for the work branch.")
    if has_clone():
        return existing_clone_result(url, source, source_commit, work, read_only=raw_ro, pr_number=raw_pr)
    os.makedirs(workspace(), exist_ok=True)
    if os.listdir(workspace()):
        raise RefusalError("/workspace is not empty and holds no clone. Use a new pod.")

    token_override = text_field(body, "token", required=False)
    credential_file = text_field(body, "credential_file", required=False)
    if credential_file and credential_file != f"/credentials/{checkout}/token":
        raise RefusalError("The credential_file does not belong to the selected checkout.")
    config, secrets = auth(url, token_override, credential_file)
    code, out, err = git_with_config(["clone", "--branch", source, "--", url, workspace()], "/", False, config)
    output = scrub(out + err, secrets)
    if code != 0:
        empty_workspace()
        return {"ok": False, "error": clone_error(output, source), "output": output}
    pr_ref = ""
    if raw_pr > 0:
        remote_pr_ref = f"refs/remotes/origin/pr-{raw_pr}"
        f_code, f_out, f_err = git_with_config(
            ["-C", workspace(), "fetch", "--quiet", url, f"refs/pull/{raw_pr}/head:{remote_pr_ref}"],
            "/",
            False,
            config,
        )
        f_output = scrub(f_out + f_err, secrets)
        output += f_output
        if f_code != 0:
            empty_workspace()
            return {"ok": False, "error": f"Could not fetch pull request #{raw_pr}: {last_line(f_output)}", "output": output}
        pr_ref = remote_pr_ref
    give_to_work_user(workspace())
    result = finish_clone(url, source, source_commit, work, name, email, output, read_only=raw_ro, pr_number=raw_pr, pr_ref=pr_ref)
    result["checkout"] = checkout
    result["path"] = workspace()
    return result


def clone_error(output: str, source: str) -> str:
    """Turn the output of a failed clone into a sentence the caller can act on."""
    lowered = output.lower()
    if "remote branch" in lowered and "not found" in lowered:
        return f"The source branch {source!r} does not exist in the repository. Check the branch name."
    if is_refused(lowered):
        return "The repository refused access. Check the repository URL and its credential on the Connectors page."
    if "could not resolve host" in lowered or "failed to connect" in lowered or "couldn't connect" in lowered:
        return f"The repository host cannot be reached from the pod: {last_line(output)}"
    if "not found" in lowered or "does not appear to be a git repository" in lowered or "does not exist" in lowered:
        return "No repository was found at this URL. Check the repository URL on the Connectors page."
    return f"The clone failed: {last_line(output)}"


def is_refused(lowered: str) -> bool:
    """True when the lowercase git output says the repository refused access."""
    signs = (
        "authentication failed",
        "could not read username",
        "could not read password",
        "terminal prompts disabled",
        "returned error: 401",
        "returned error: 403",
        "permission to",
        "access denied",
    )
    return any(sign in lowered for sign in signs)


# ---------------------------------------------------------------- /protect


def normal_pattern(pattern: str) -> str:
    """The pattern without surrounding spaces and without a leading `./` or `/`."""
    text = pattern.strip()
    while text.startswith("./"):
        text = text[2:]
    return text.lstrip("/")


def glob_regex(pattern: str) -> re.Pattern[str]:
    """Translate a glob with `**` into a regular expression over a path with `/`."""
    text = normal_pattern(pattern)
    out: list[str] = []
    index = 0
    while index < len(text):
        if text.startswith("**/", index):
            out.append("(?:.*/)?")
            index += 3
        elif text.startswith("**", index):
            out.append(".*")
            index += 2
        elif text[index] == "*":
            out.append("[^/]*")
            index += 1
        elif text[index] == "?":
            out.append("[^/]")
            index += 1
        else:
            out.append(re.escape(text[index]))
            index += 1
    return re.compile("".join(out) + "/?")


type Compiled = Sequence[tuple[str, re.Pattern[str]]]


def _matched(compiled: Compiled, relative: str, is_dir: bool) -> list[str]:
    """The patterns that match the path `relative`."""
    return [pattern for pattern, regex in compiled if regex.fullmatch(relative) or (is_dir and regex.fullmatch(relative + "/"))]


def _collect(folder: str, relative: str, inside: bool, compiled: Compiled, used: set[str], folders: list[str], files: list[str]) -> None:
    """Add the protected entries below `folder` to `folders` and `files`, and the patterns that matched to `used`."""
    for name in sorted(os.listdir(folder)):
        if name == ".git":
            continue
        path = os.path.join(folder, name)
        rel = name if relative == "" else relative + "/" + name
        is_dir = os.path.isdir(path) and not os.path.islink(path)
        hits = _matched(compiled, rel, is_dir)
        used.update(hits)
        protected = inside if inside else bool(hits)
        if is_dir:
            if protected:
                folders.append(rel)
            _collect(path, rel, protected, compiled, used, folders, files)
        elif protected:
            files.append(rel)


def _holders(folders: Sequence[str], files: Sequence[str]) -> list[str]:
    """The unprotected folders above the protected entries, up to the root, which is ''."""
    protected_folders = set(folders)
    holders: set[str] = set()
    for rel in [*folders, *files]:
        parent = rel.rsplit("/", 1)[0] if "/" in rel else ""
        while parent not in protected_folders and parent not in holders:
            holders.add(parent)
            if parent == "":
                break
            parent = parent.rsplit("/", 1)[0] if "/" in parent else ""
    return sorted(holders)


def plan_protection(root: str, patterns: Sequence[str]) -> tuple[list[str], list[str], list[str], list[str]]:
    """Decide what `patterns` protect below `root`.

    Returns (folders, files, holders, unmatched), paths relative to root with `/`:
    folders and files become owned by the guard user; holders are the folders above
    them, which get the sticky bit so that their protected entries cannot be renamed
    or deleted. A matched folder is protected with everything in it. `.git` is never
    touched.
    """
    compiled = [(pattern, glob_regex(pattern)) for pattern in patterns]
    used: set[str] = set()
    folders: list[str] = []
    files: list[str] = []
    _collect(root, "", False, compiled, used, folders, files)
    unmatched = [pattern for pattern, _ in compiled if pattern not in used]
    return folders, files, _holders(folders, files), unmatched


def apply_protection_with_chown(
    root: str, folders: Sequence[str], files: Sequence[str], holders: Sequence[str], chown: Callable[[str, int, int], None]
) -> None:
    """Carry out a plan of plan_protection using a caller-supplied chown implementation."""
    for rel in holders:
        path = os.path.join(root, rel) if rel else root
        chown(path, GUARD_UID, WORK_GID)
        # Sticky bit requires guard ownership while keeping the directory writable by dev (group 1000).
        os.chmod(path, 0o1770)
    for rel in folders:
        path = os.path.join(root, rel)
        chown(path, GUARD_UID, WORK_GID)
        # Protected folders must remain readable and traversable by dev (group 1000) without write access.
        os.chmod(path, 0o750)
    for rel in files:
        path = os.path.join(root, rel)
        chown(path, GUARD_UID, GUARD_UID)
        if os.path.islink(path):
            continue
        mode = stat.S_IMODE(os.lstat(path).st_mode)
        new = (mode | 0o444) & ~0o022 & 0o777
        if mode & 0o111:
            new |= 0o111
        os.chmod(path, new)


def apply_protection(root: str, folders: Sequence[str], files: Sequence[str], holders: Sequence[str]) -> None:
    """Carry out a plan of plan_protection using os.lchown."""
    apply_protection_with_chown(root, folders, files, holders, os.lchown)


def protect(body: JsonObject) -> JsonObject:
    """Make the files and folders that match the patterns read-only for the work user."""
    select_checkout(body)
    paths = text_list(body.get("paths"))
    if paths is None or not all(item.strip() for item in paths):
        raise RefusalError('The field paths must be a list of glob patterns, for example ["tests/**", "verify.sh"].')
    if not os.path.isdir(workspace()):
        raise RefusalError("The workspace directory does not exist.")
    for pattern in paths:
        if normal_pattern(pattern).split("/")[0] == ".git" or ".." in pattern.split("/"):
            raise RefusalError(f"The pattern {pattern!r} is not allowed: .git and paths outside /workspace cannot be protected.")
    if os.geteuid() != 0:
        raise RefusalError("The git-helper does not run as root, so it cannot protect files.")
    folders, files, holders, unmatched = plan_protection(workspace(), paths)
    apply_protection(workspace(), folders, files, holders)
    output = f"Protected {len(files)} files and {len(folders)} folders."
    if unmatched:
        output += " These patterns matched nothing: {}.".format(", ".join(unmatched))
    return {"ok": True, "protected": sorted(folders + files), "unmatched": unmatched, "output": output}


# ---------------------------------------------------------------- /push


def _push_branch_bundle(url: str, ref: str, branch: str, commit: str, notes: str, token_override: str) -> JsonObject:
    """Export `ref` from `/workspace` into a clean bare repo and push to `url`."""
    with tempfile.TemporaryDirectory(prefix="push-") as private:
        # The branch leaves the agent's repository as data; the push runs in a repository
        # whose config and hooks the agent cannot reach.
        code, bundle, err = git_bytes(["bundle", "create", "-", ref], workspace(), True, (), GIT_TIMEOUT)
        if code != 0:
            return {"ok": False, "error": f"The branch could not be read from the pod: {last_line(err)}", "output": err}
        bundle_file = os.path.join(private, "branch.bundle")
        with open(bundle_file, "wb") as handle:
            handle.write(bundle)
        repo = os.path.join(private, "repo.git")
        for step in (["init", "--quiet", "--bare", repo], ["-C", repo, "fetch", "--quiet", bundle_file, ref + ":" + ref]):
            code, out, err = git(step, private, as_work=False)
            if code != 0:
                return {"ok": False, "error": f"The branch could not be prepared for the push: {last_line(out + err)}", "output": out + err}
        config, secrets = auth(url, token_override, "")
        code, out, err = git_with_config(["-C", repo, "push", url, ref + ":" + ref], private, False, config)
    output = scrub(out + err, secrets)
    if code != 0:
        return {"ok": False, "error": push_error(output, branch), "output": output}
    git(["update-ref", "refs/remotes/origin/" + branch, commit], workspace(), as_work=True)
    return {"ok": True, "output": (output.strip() + notes).strip(), "branch": branch, "commit": commit}


def push(body: JsonObject) -> JsonObject:
    """Push the work branch from a private repository that the agent cannot reach."""
    select_checkout(body)
    branch = check_branch(text_field(body, "branch", True), "branch")
    state = load_state()
    if state.get("read_only"):
        raise RefusalError("This dev pod is read-only and cannot push branches.")
    raw_url = text_field(body, "url", required=False)
    state_url = state.get("url")
    url = raw_url if raw_url else (state_url if isinstance(state_url, str) else "")
    if not url:
        raise RefusalError('The git-helper does not know the repository URL of this pod. Send it as "url".')
    url = check_url(url)
    need_clone()
    if state.get("work_branch") and branch != state["work_branch"]:
        raise RefusalError("Only the work branch {!r} of this pod can be pushed, not {!r}.".format(state["work_branch"], branch))
    if branch == state.get("source_branch"):
        raise RefusalError(f"The source branch {branch!r} cannot be pushed. Only the work branch can.")
    ref = "refs/heads/" + branch
    code, head, _ = git(["rev-parse", "--verify", "--quiet", ref + "^{commit}"], workspace(), as_work=True)
    if code != 0:
        raise RefusalError(f"The branch {branch!r} does not exist in the pod. Commit on the work branch first.")
    commit = head.strip()
    notes = ""
    code, status, _ = git(["status", "--porcelain"], workspace(), as_work=True)
    changed = len([line for line in status.splitlines() if line.strip()]) if code == 0 else 0
    if changed:
        notes = f"\nNote: {changed} files have changes that are not committed. They were not pushed."
    return _push_branch_bundle(url, ref, branch, commit, notes, text_field(body, "token", required=False))


def push_error(output: str, branch: str) -> str:
    """Turn the output of a failed push into a sentence the caller can act on."""
    lowered = output.lower()
    if "non-fast-forward" in lowered or "fetch first" in lowered:
        return (
            f"The repository already has other commits on the branch {branch!r}, so the push was refused. "
            "A person must look at the branch in the repository."
        )
    if is_refused(lowered):
        return (
            "The repository refused the push: it has no credential that may write. A person must store "
            "a read-and-write credential for the repository on the Connectors page. The commits stay in the pod."
        )
    if "could not resolve host" in lowered or "failed to connect" in lowered or "couldn't connect" in lowered:
        return f"The repository host cannot be reached from the pod: {last_line(output)}"
    return f"The push failed: {last_line(output)}"


# ---------------------------------------------------------------- /patch and /git


def patch(body: JsonObject) -> JsonObject:
    """Return the commits since `base` as one patch text and as a list."""
    select_checkout(body)
    base = check_revision(text_field(body, "base", True), "base")
    need_clone()
    code, _, _ = git(["rev-parse", "--verify", "--quiet", base + "^{commit}"], workspace(), as_work=True)
    if code != 0:
        raise RefusalError(f"The base {base!r} is not a commit or branch of this repository.")
    span = base + "..HEAD"
    code, text, err = git(["format-patch", "--stdout", span], workspace(), as_work=True)
    if code != 0:
        return {"ok": False, "error": f"The patch could not be made: {last_line(err)}"}
    code, log, err = git(["log", "--reverse", "--format=%H%x1f%s%x1f%an", span], workspace(), as_work=True)
    if code != 0:
        return {"ok": False, "error": f"The commits could not be listed: {last_line(err)}"}
    commits: list[dict[str, str]] = []
    for line in log.splitlines():
        fields = line.split("\x1f")
        if len(fields) == 3:
            commits.append({"hash": fields[0], "subject": fields[1], "author": fields[2]})
    return {"ok": True, "patch": text, "commits": commits}


def view(body: JsonObject) -> JsonObject:
    """Run one read-only git subcommand in the workspace and return its output."""
    select_checkout(body)
    args = text_list(body.get("args"))
    if not args:
        raise RefusalError("The field args must be a list of texts that starts with a git subcommand.")
    if args[0] not in READ_ONLY:
        raise RefusalError("git {} is not allowed here. Only these read-only subcommands are: {}.".format(args[0], ", ".join(READ_ONLY)))
    for item in args[1:]:
        if item.startswith(("--output", "--ext-diff", "--textconv", "--no-index", "--exec")) or "\x00" in item:
            raise RefusalError(f"The option {item} is not allowed in a read-only view.")
    need_clone()
    command = [args[0]]
    if args[0] in ("log", "diff", "show"):
        command += ["--no-ext-diff", "--no-textconv"]
    code, out, err = git(["--no-optional-locks"] + command + args[1:], workspace(), as_work=True)
    if len(out) > VIEW_LIMIT:
        out = out[:VIEW_LIMIT] + f"\n[output cut: showing the first {VIEW_LIMIT} of {len(out)} characters]\n"
    if code != 0:
        return {"ok": False, "error": f"git {args[0]} failed: {last_line(err or out)}", "output": out + err}
    return {"ok": True, "output": out}


ROUTES = {"/clone": clone, "/protect": protect, "/push": push, "/patch": patch, "/git": view}


def main() -> None:
    """Serve the git-helper until the container stops."""
    token = take_token()
    os.makedirs(HELPER_HOME, exist_ok=True)
    server = serve(int(required_env("PORT")), token, ROUTES, required_env("BIND_HOST"), ())
    server.serve_forever()


if __name__ == "__main__":
    main()
