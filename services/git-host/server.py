"""Git host: serves bare repositories over HTTP with git http-backend.

Standard library only. At start it optionally runs a seed script mounted outside
the service image, then it serves /<name>.git/... for clone, fetch and push.
Push needs no credential: this host is for the course exercises only.

GET /healthz answers "ok"; GET / and /browse/<name>.git provide a read-only
repository browser for people. Git's smart HTTP endpoints stay unchanged.
"""

import html
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, cast
from urllib.parse import parse_qs, unquote, urlencode


def required_env(name: str) -> str:
    """Return the value of an environment variable; report it and exit with code 1 when it is missing or empty."""
    value = os.environ.get(name)
    if not value:
        sys.stderr.write(f"The environment variable {name} is missing or empty.\n")
        sys.exit(1)
    return value


def required_int_env(name: str) -> int:
    """Return a positive integer from an environment variable; report invalid values and exit with code 1."""
    raw = required_env(name)
    try:
        value = int(raw, 10)
    except ValueError:
        sys.stderr.write(f"The environment variable {name} must be an integer, got {raw!r}.\n")
        sys.exit(1)
    if value <= 0:
        sys.stderr.write(f"The environment variable {name} must be positive, got {value}.\n")
        sys.exit(1)
    return value


DATA = required_env("GIT_HOST_DATA")
SEED_SCRIPT = os.path.join(required_env("SEED_DIR"), "seed.sh")
PATH = required_env("PATH")
HOME = required_env("HOME")
MAX_BODY = required_int_env("GIT_HOST_MAX_BODY_BYTES")
REPOSITORY_PATH = re.compile(r"/[A-Za-z0-9][A-Za-z0-9._-]*\.git/[A-Za-z0-9._/-]+")
BROWSE_PATH = re.compile(r"/browse/([A-Za-z0-9][A-Za-z0-9._-]*)\.git")
API_PR_PATH = re.compile(r"/api/repos/([A-Za-z0-9][A-Za-z0-9._-]*)\.git/pulls(?:/([1-9][0-9]*)(?:/(comments|merge))?)?")
MAX_PREVIEW = required_int_env("GIT_HOST_MAX_PREVIEW_BYTES")
PR_LOCK = threading.Lock()


def git_with_env(repo: str, env: dict[str, str], *args: str) -> bytes:
    """Run a git command in a repository with extra environment variables and return its output."""
    merged_env = os.environ.copy()
    merged_env.update(env)
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, check=True, env=merged_env).stdout


def git(repo: str, *args: str) -> bytes:
    """Run a git command in a repository and return its output."""
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, check=True).stdout


def now_iso() -> str:
    """Return the current UTC timestamp in ISO-8601 format."""
    return datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def format_timestamp(iso: str) -> str:
    """Format an ISO-8601 timestamp as YYYY-MM-DD HH:MM:SS for display."""
    raw = (iso or "").strip()
    if not raw:
        return ""
    try:
        dt = datetime.fromisoformat(raw.replace("Z", "+00:00"))
        return dt.strftime("%Y-%m-%d %H:%M:%S")
    except ValueError:
        return raw[:19].replace("T", " ")


def time_html(iso: str) -> str:
    """Render a formatted timestamp element with the full ISO value as tooltip."""
    formatted = format_timestamp(iso)
    if not formatted:
        return '<span class="muted">—</span>'
    escaped_iso = html.escape(iso, quote=True)
    return f'<time datetime="{escaped_iso}" title="{escaped_iso}">{html.escape(formatted)}</time>'


def path_dates(repo: str, commit: str, path: str) -> tuple[str, str]:
    """Return (created_iso, modified_iso) for a file or directory at commit."""
    lines = git(repo, "log", "--format=%aI", commit, "--", path).decode("utf-8", "replace").splitlines()
    if not lines:
        return "", ""
    return lines[-1], lines[0]


def branch_created(repo: str, ref: str, default: str) -> str:
    """Return the creation timestamp of a branch."""
    if ref != default and default:
        base = subprocess.run(
            ["git", "-C", repo, "merge-base", f"refs/heads/{default}", f"refs/heads/{ref}"],
            capture_output=True,
        )
        if base.returncode == 0:
            base_oid = base.stdout.decode().strip()
            unique = git(repo, "log", "--reverse", "--format=%aI", f"{base_oid}..refs/heads/{ref}").decode("utf-8", "replace").splitlines()
            if unique:
                return unique[0]
    lines = git(repo, "log", "--format=%aI", f"refs/heads/{ref}").decode("utf-8", "replace").splitlines()
    if not lines:
        return ""
    return lines[-1] if ref == default else lines[0]


def safe_path(path: str) -> bool:
    """Tell whether a path stays inside the repository tree."""
    return len(path) <= 1024 and bool(path) and not path.startswith("/") and all(part not in ("", ".", "..") for part in path.split("/"))


def link(base: str, **params: str) -> str:
    """Build an HTML-escaped link with query parameters."""
    query = urlencode(params)
    return html.escape(base + ("?" + query if query else ""), quote=True)


def page(title: str, body: str, home: str) -> str:
    """Wrap a body in the HTML page layout."""
    return (
        '<!doctype html><html lang="en"><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width,initial-scale=1">'
        f"<title>{html.escape(title)}</title><style>"
        ":root{color-scheme:light dark;font:14px/1.45 -apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif}"
        "*{box-sizing:border-box}body{margin:0;background:#f4f6f8;color:#161b24}"
        "main{max-width:1100px;margin:auto;padding:32px 24px}header{background:#eceff3;border-bottom:1px solid #d9dee6;padding:16px 24px}"
        "header a{font-weight:600}h1{font-size:24px;line-height:1.25;margin:12px 0 24px}h2{font-size:16px;margin:24px 0 12px}"
        "a{color:#2f6fde;text-decoration:none}a:hover{text-decoration:underline}"
        "table{width:100%;border-collapse:collapse;background:#fff;border:1px solid #d9dee6}"
        "th,td{text-align:left;padding:10px 16px;border-bottom:1px solid #d9dee6;vertical-align:top}th{font-size:12px;color:#5b6675}"
        "tr:last-child td{border-bottom:0}.muted{color:#5b6675}.mono,pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace}"
        "nav{display:flex;gap:16px;margin-bottom:16px}nav .current{font-weight:600;color:inherit}"
        "pre{background:#fff;border:1px solid #d9dee6;padding:16px;overflow:auto;white-space:pre-wrap;overflow-wrap:anywhere}"
        "aside{display:flex;gap:8px;flex-wrap:wrap;margin:16px 0}"
        "aside a{padding:5px 10px;border:1px solid #d9dee6;border-radius:6px;background:#fff}"
        "aside .current{border-color:#2f6fde}"
        ".badge{display:inline-block;padding:2px 8px;border-radius:999px;font-size:12px;font-weight:600}"
        ".badge-open{background:#e7f5ec;color:#1f8a4c}.badge-merged{background:#eee9fc;color:#6c2bd9}"
        ".pr-form{display:grid;gap:10px;max-width:600px;margin:12px 0;padding:16px;background:#fff;border:1px solid #d9dee6}"
        ".pr-form label{display:grid;gap:4px;font-size:12px;color:#5b6675}"
        ".pr-form input,.pr-form select,.pr-form textarea{"
        "font:inherit;padding:6px 10px;border:1px solid #d9dee6;border-radius:6px;background:#f4f6f8;color:inherit}"
        "button.btn{"
        "font:inherit;font-weight:600;padding:6px 14px;border:1px solid #d9dee6;border-radius:6px;"
        "background:#fff;color:inherit;cursor:pointer}"
        ".btn-primary{background:#2f6fde;border-color:#2f6fde;color:#fff}"
        ".pr-card{padding:16px;background:#fff;border:1px solid #d9dee6;margin:12px 0}"
        "@media(prefers-color-scheme:dark){body{background:#12161c;color:#e7ebf2}header{background:#151a21;border-color:#2a3140}"
        "table,pre,aside a,.pr-form,.pr-card,button.btn{background:#1a1f27;border-color:#2a3140}"
        ".pr-form input,.pr-form select,.pr-form textarea{background:#12161c;border-color:#2a3140}"
        ".badge-open{background:#133322;color:#6ee7a0}.badge-merged{background:#251b40;color:#c4b5fd}"
        "th,td{border-color:#2a3140}th,.muted{color:#9aa5b5}a{color:#6b9cf5}}"
        f'</style><header><a href="{home}">Git host</a></header><main>' + body + "</main></html>"
    )


def branch_names(repo: str) -> list[str]:
    """List the branches of a repository."""
    return [
        line.split("\x00", 1)[0]
        for line in git(repo, "for-each-ref", "--format=%(refname:short)%00%(objectname)", "refs/heads")
        .decode("utf-8", "replace")
        .splitlines()
    ]


def pr_dir(repo: str) -> str:
    """Return the directory storing pull requests for a repository."""
    return os.path.join(repo, "pull-requests")


def write_json_atomic(path: str, data: dict[str, Any]) -> None:
    """Atomically write a JSON document to path."""
    directory = os.path.dirname(path)
    os.makedirs(directory, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(prefix=".pr-", suffix=".json", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(data, handle, indent=2)
        os.replace(tmp_path, path)
    except Exception:
        if os.path.exists(tmp_path):
            os.unlink(tmp_path)
        raise


def query_param(query: dict[str, list[str]], key: str) -> str:
    """Return the first query value for `key`, or '' when absent."""
    values = query.get(key)
    return values[0] if values else ""


def payload_str(payload: dict[str, Any], key: str) -> str:
    """Return a string value from a JSON payload, or '' when absent."""
    value = payload.get(key)
    return "" if value is None else str(value)


def list_prs(repo: str) -> list[dict[str, Any]]:
    """List all pull requests for a repository, newest first."""
    directory = pr_dir(repo)
    if not os.path.isdir(directory):
        return []
    items: list[dict[str, Any]] = []
    for entry in os.listdir(directory):
        if not entry.endswith(".json") or not entry[:-5].isdigit():
            continue
        with open(os.path.join(directory, entry), encoding="utf-8") as handle:
            items.append(json.load(handle))
    items.sort(key=lambda item: int(item["number"]), reverse=True)
    return items


def read_pr(repo: str, number: int) -> dict[str, Any]:
    """Read a single pull request by number."""
    path = os.path.join(pr_dir(repo), f"{number}.json")
    if not os.path.isfile(path):
        raise ValueError("No such pull request")
    with open(path, encoding="utf-8") as handle:
        data: dict[str, Any] = json.load(handle)
    return data


def create_pr(repo: str, title: str, body: str, head: str, base: str, created_by: str) -> dict[str, Any]:
    """Create and persist a pull request record in the repository."""
    clean_title = title.strip()
    clean_head = head.strip()
    clean_base = base.strip()
    if not clean_title:
        raise ValueError("Pull request needs a title")
    if not clean_head or not clean_base or clean_head == clean_base:
        raise ValueError("Pull request needs distinct head and base branches")
    with PR_LOCK:
        existing = list_prs(repo)
        next_number = max((int(item["number"]) for item in existing), default=0) + 1
        stamp = now_iso()
        pr: dict[str, Any] = {
            "number": next_number,
            "title": clean_title,
            "body": body,
            "head": clean_head,
            "base": clean_base,
            "state": "open",
            "created": stamp,
            "updated": stamp,
            "created_by": created_by.strip(),
            "comments": [],
        }
        write_json_atomic(os.path.join(pr_dir(repo), f"{next_number}.json"), pr)
    return pr


def update_pr(repo: str, number: int, title: str | None, body: str | None) -> dict[str, Any]:
    """Update title and/or body of an existing pull request."""
    with PR_LOCK:
        pr = read_pr(repo, number)
        if title is not None and title.strip():
            pr["title"] = title.strip()
        if body is not None:
            pr["body"] = body
        pr["updated"] = now_iso()
        write_json_atomic(os.path.join(pr_dir(repo), f"{number}.json"), pr)
    return pr


def comment_pr(repo: str, number: int, body: str, author: str) -> dict[str, Any]:
    """Add a comment to a pull request."""
    clean_body = body.strip()
    if not clean_body:
        raise ValueError("Comment needs text")
    with PR_LOCK:
        pr = read_pr(repo, number)
        comments = list(pr["comments"])
        comments.append({"body": clean_body, "author": author.strip(), "created": now_iso()})
        pr["comments"] = comments
        pr["updated"] = now_iso()
        write_json_atomic(os.path.join(pr_dir(repo), f"{number}.json"), pr)
    return pr


def merge_pr(repo: str, number: int, merged_by: str) -> dict[str, Any]:
    """Merge a pull request's head branch into its base branch in the bare repository."""
    with PR_LOCK:
        pr = read_pr(repo, number)
        if pr.get("state") != "open":
            raise ValueError("Pull request is not open")
        head_ref = f"refs/heads/{pr['head']}"
        base_ref = f"refs/heads/{pr['base']}"
        refs = set(branch_names(repo))
        if pr["head"] not in refs or pr["base"] not in refs:
            raise ValueError("Both head and base branches must exist in the repository to merge")
        base_oid = git(repo, "rev-parse", "--verify", f"{base_ref}^{{commit}}").decode().strip()
        head_oid = git(repo, "rev-parse", "--verify", f"{head_ref}^{{commit}}").decode().strip()
        merged = subprocess.run(
            ["git", "-C", repo, "merge-tree", "--write-tree", base_oid, head_oid],
            capture_output=True,
        )
        if merged.returncode != 0:
            raise ValueError("Merge conflict: branches cannot be merged cleanly")
        tree_oid = merged.stdout.decode().strip().splitlines()[0]
        clean_merged_by = merged_by.strip()
        who = clean_merged_by if clean_merged_by else "Git host"
        author_env = {
            "GIT_AUTHOR_NAME": who,
            "GIT_AUTHOR_EMAIL": "git-host@opensoftwarefactory.local",
            "GIT_COMMITTER_NAME": who,
            "GIT_COMMITTER_EMAIL": "git-host@opensoftwarefactory.local",
        }
        message = f"Merge pull request #{number}: {pr['title']}"
        new_commit = git_with_env(repo, author_env, "commit-tree", tree_oid, "-p", base_oid, "-p", head_oid, "-m", message).decode().strip()
        git(repo, "update-ref", base_ref, new_commit, base_oid)
        stamp = now_iso()
        pr["state"] = "merged"
        pr["merged_at"] = stamp
        pr["merged_by"] = who
        pr["merge_commit"] = new_commit
        pr["updated"] = stamp
        write_json_atomic(os.path.join(pr_dir(repo), f"{number}.json"), pr)
    return pr


def commits_view(repo: str, ref: str, commit: str) -> str:
    """Render the table of recent commits."""
    rows: list[str] = []
    for line in git(repo, "log", "-n", "50", "--format=%H%x00%h%x00%aI%x00%an%x00%s", commit).decode("utf-8", "replace").splitlines():
        full, short, date, author, subject = (line.split("\x00", 4) + [""] * 5)[:5]
        rows.append(
            f'<tr><td><a href="{link("", view="commit", ref=ref, commit=full)}">{html.escape(subject)}</a></td>'
            f'<td class="mono" title="{html.escape(full)}">{html.escape(short)}</td>'
            f"<td>{html.escape(author)}</td><td>{time_html(date)}</td></tr>"
        )
    return (
        "<table><thead><tr><th>Commit</th><th>Hash</th><th>Author</th><th>Date &amp; time</th></tr></thead><tbody>"
        + "".join(rows)
        + "</tbody></table>"
    )


def commit_view(repo: str, ref: str, commit: str, selected: str) -> str:
    """Render the patch of one recent commit."""
    visible = git(repo, "rev-list", "-n", "50", commit).decode().splitlines()
    if selected not in visible:
        raise ValueError("No such commit in recent history")
    patch = git(repo, "show", "--format=fuller", "--stat", "--patch", "--no-ext-diff", selected)
    body = f'<p><a href="{link("", view="commits", ref=ref)}">Recent commits</a></p>'
    body += "<pre>" + html.escape(patch[:MAX_PREVIEW].decode("utf-8", "replace")) + "</pre>"
    if len(patch) > MAX_PREVIEW:
        body += '<p class="muted">Patch preview truncated.</p>'
    return body


def file_view(repo: str, commit: str, path: str) -> str:
    """Render the preview of one file."""
    if not safe_path(path):
        raise ValueError("Invalid file path")
    oid = git(repo, "rev-parse", "--verify", f"{commit}:{path}").decode().strip()
    if git(repo, "cat-file", "-t", oid).strip() != b"blob":
        raise ValueError("Not a file")
    created, modified = path_dates(repo, commit, path)
    size = int(git(repo, "cat-file", "-s", oid))
    body = f'<h2>{html.escape(path)}</h2><p class="muted">Created {time_html(created)} · Modified {time_html(modified)}</p>'
    if size > MAX_PREVIEW:
        return body + '<p class="muted">File is too large to preview.</p>'
    data = git(repo, "cat-file", "blob", oid)
    return body + (
        '<p class="muted">Binary file</p>' if b"\x00" in data else "<pre>" + html.escape(data.decode("utf-8", "replace")) + "</pre>"
    )


def files_view(repo: str, ref: str, commit: str, path: str) -> str:
    """Render the listing of one directory."""
    if path and not safe_path(path):
        raise ValueError("Invalid directory path")
    treeish = commit + (":" + path if path else "")
    entries = git(repo, "ls-tree", "-z", treeish).split(b"\x00")
    body = f'<p><a href="{link("", ref=ref)}">Root</a> / {html.escape(path)}</p>' if path else ""
    rows: list[str] = []
    for entry in entries:
        if not entry:
            continue
        meta, raw_name = entry.split(b"\t", 1)
        _, kind, _ = meta.decode().split(" ", 2)
        filename = raw_name.decode("utf-8", "replace")
        child = path + "/" + filename if path else filename
        created, modified = path_dates(repo, commit, child)
        target = link("", view="files" if kind == "tree" else "file", ref=ref, path=child)
        rows.append(
            f'<tr><td><a href="{target}">{html.escape(filename)}{"/" if kind == "tree" else ""}</a></td>'
            f'<td class="muted">{"Folder" if kind == "tree" else "File"}</td>'
            f"<td>{time_html(created)}</td><td>{time_html(modified)}</td></tr>"
        )
    return (
        body
        + "<table><thead><tr><th>Name</th><th>Type</th><th>Created</th><th>Modified</th></tr></thead><tbody>"
        + "".join(rows)
        + "</tbody></table>"
    )


def pulls_view(repo: str, ref: str, refs: list[str], default: str) -> str:
    """Render the pull requests list and creation form."""
    prs = list_prs(repo)
    rows: list[str] = []
    for pr in prs:
        number = int(pr["number"])
        state = str(pr["state"])
        badge_class = "badge-merged" if state == "merged" else "badge-open"
        rows.append(
            f'<tr><td class="mono">#{number}</td>'
            f'<td><a href="{link("", view="pull", ref=ref, pr=str(number))}">{html.escape(str(pr["title"]))}</a></td>'
            f'<td class="mono">{html.escape(str(pr["head"]))} → {html.escape(str(pr["base"]))}</td>'
            f'<td><span class="badge {badge_class}">{html.escape(state)}</span></td>'
            f"<td>{time_html(str(pr['created']))}</td></tr>"
        )
    table = (
        "<table><thead><tr><th>#</th><th>Title</th><th>Branches</th><th>State</th><th>Created</th></tr></thead><tbody>"
        + "".join(rows)
        + "</tbody></table>"
        if rows
        else '<p class="muted">No pull requests yet.</p>'
    )
    options = "".join(f'<option value="{html.escape(branch, quote=True)}">{html.escape(branch)}</option>' for branch in refs)
    default_options = "".join(
        f'<option value="{html.escape(branch, quote=True)}"{" selected" if branch == default else ""}>{html.escape(branch)}</option>'
        for branch in refs
    )
    form = (
        f'<details style="margin-top:16px"><summary>New pull request</summary>'
        f'<form class="pr-form" method="post" action="{link("", ref=ref)}">'
        f'<input type="hidden" name="action" value="create_pr">'
        f'<label>Head branch<select name="head">{options}</select></label>'
        f'<label>Base branch<select name="base">{default_options}</select></label>'
        f'<label>Title<input type="text" name="title" required></label>'
        f'<label>Description<textarea name="body" rows="4"></textarea></label>'
        f'<div><button class="btn btn-primary" type="submit">Create pull request</button></div>'
        f"</form></details>"
    )
    return table + form


def pull_view(repo: str, ref: str, pr_param: str, error: str) -> str:
    """Render one pull request, its diff, commits, comments, and merge control."""
    if not pr_param.isdigit():
        raise ValueError("Invalid pull request number")
    number = int(pr_param)
    pr = read_pr(repo, number)
    state = str(pr["state"])
    badge_class = "badge-merged" if state == "merged" else "badge-open"
    head_branch = str(pr["head"])
    base_branch = str(pr["base"])
    refs = set(branch_names(repo))
    can_diff = head_branch in refs and base_branch in refs
    meta = [
        f'<span class="badge {badge_class}">{html.escape(state)}</span>',
        f"<span>Created {time_html(str(pr['created']))}</span>",
    ]
    if pr.get("created_by"):
        meta.append(f"<span>by {html.escape(str(pr['created_by']))}</span>")
    if state == "merged" and pr.get("merged_at"):
        meta.append(f"<span>Merged {time_html(str(pr['merged_at']))}</span>")
    header = (
        f'<p><a href="{link("", view="pulls", ref=ref)}">All pull requests</a></p>'
        f'<div class="pr-card">'
        f"<h2>#{number} {html.escape(str(pr['title']))}</h2>"
        f'<p class="muted">{" · ".join(meta)}</p>'
        f'<p class="mono">{html.escape(head_branch)} → {html.escape(base_branch)}</p>'
        + (f'<p style="white-space:pre-wrap">{html.escape(str(pr["body"]))}</p>' if pr.get("body") else "")
    )
    if error:
        header += f'<p style="color:#c23a3a">{html.escape(error)}</p>'
    if state == "open":
        if can_diff:
            header += (
                f'<form method="post" action="{link("", view="pull", ref=ref, pr=str(number))}">'
                f'<input type="hidden" name="action" value="merge">'
                f'<button class="btn btn-primary" type="submit">Merge pull request</button></form>'
            )
        else:
            header += '<p class="muted">Push the head branch to inspect diff and merge.</p>'
    header += "</div>"

    commits_html = ""
    diff_html = ""
    if can_diff:
        commit_rows: list[str] = []
        log_out = git(
            repo,
            "log",
            "-n",
            "50",
            "--format=%H%x00%h%x00%aI%x00%an%x00%s",
            f"refs/heads/{base_branch}..refs/heads/{head_branch}",
        ).decode("utf-8", "replace")
        for line in log_out.splitlines():
            full, short, date, author, subject = (line.split("\x00", 4) + [""] * 5)[:5]
            commit_rows.append(
                f'<tr><td><a href="{link("", view="commit", ref=head_branch, commit=full)}">{html.escape(subject)}</a></td>'
                f'<td class="mono">{html.escape(short)}</td><td>{html.escape(author)}</td><td>{time_html(date)}</td></tr>'
            )
        if commit_rows:
            commits_html = (
                "<h2>Commits</h2>"
                "<table><thead><tr><th>Commit</th><th>Hash</th><th>Author</th><th>Date &amp; time</th></tr></thead><tbody>"
                + "".join(commit_rows)
                + "</tbody></table>"
            )
        patch = git(repo, "diff", f"refs/heads/{base_branch}...refs/heads/{head_branch}")
        diff_html = (
            "<h2>Diff</h2><pre>" + (html.escape(patch[:MAX_PREVIEW].decode("utf-8", "replace")) if patch else "No changes.") + "</pre>"
        )

    comments = list(pr["comments"])
    comment_cards = "".join(
        f'<div class="pr-card"><p class="muted">{html.escape(str(c.get("author") or "Comment"))} · '
        f"{time_html(str(c['created']))}</p>"
        f'<p style="white-space:pre-wrap">{html.escape(str(c["body"]))}</p></div>'
        for c in comments
    )
    comment_form = (
        f'<form class="pr-form" method="post" action="{link("", view="pull", ref=ref, pr=str(number))}">'
        f'<input type="hidden" name="action" value="comment">'
        f'<label>Add comment<textarea name="body" rows="3" required></textarea></label>'
        f'<div><button class="btn" type="submit">Comment</button></div></form>'
    )
    comments_body = comment_cards if comment_cards else '<p class="muted">No comments yet.</p>'
    return header + commits_html + diff_html + "<h2>Comments</h2>" + comments_body + comment_form


def view_body(
    repo: str,
    query: dict[str, list[str]],
    view: str,
    ref: str,
    commit: str,
    refs: list[str],
    default: str,
    error: str,
) -> str:
    """Render the part of the repository page that depends on the view."""
    if view == "commits":
        return commits_view(repo, ref, commit)
    if view == "commit":
        return commit_view(repo, ref, commit, query_param(query, "commit"))
    if view == "pulls":
        return pulls_view(repo, ref, refs, default)
    if view == "pull":
        return pull_view(repo, ref, query_param(query, "pr"), error)
    path = query_param(query, "path")
    if view == "file":
        return file_view(repo, commit, path)
    return files_view(repo, ref, commit, path)


def repository_page(repo: str, name: str, query: dict[str, list[str]], error: str) -> str:
    """Render the browser page of a repository for the requested view."""
    refs = branch_names(repo)
    default = git(repo, "symbolic-ref", "--short", "HEAD").decode().strip()
    raw_ref = query_param(query, "ref")
    ref = raw_ref if raw_ref else default
    if ref not in refs:
        raise ValueError("No such branch")
    raw_view = query_param(query, "view")
    view = raw_view if raw_view else "files"
    if view not in ("files", "commits", "file", "commit", "pulls", "pull"):
        raise ValueError("No such view")
    commit = git(repo, "rev-parse", "--verify", f"refs/heads/{ref}^{{commit}}").decode().strip()
    created = branch_created(repo, ref, default)
    pr_count = len(list_prs(repo))
    title = html.escape(name)
    branch_links = "".join(
        f'<a class="{"current" if branch == ref else ""}" href="{link("", ref=branch)}">{html.escape(branch)}</a>' for branch in refs
    )
    pulls_href = link("", view="pulls", ref=ref)
    tabs = (
        f'<nav><a class="{"current" if view in ("files", "file") else ""}" href="{link("", ref=ref)}">Files</a>'
        f'<a class="{"current" if view in ("commits", "commit") else ""}" href="{link("", view="commits", ref=ref)}">Commits</a>'
        f'<a class="{"current" if view in ("pulls", "pull") else ""}" href="{pulls_href}">Pull requests ({pr_count})</a></nav>'
    )
    body = (
        f'<a href="../">All repositories</a><h1>{title}</h1>'
        f'<div class="muted mono">{html.escape(commit[:12])} · Branch {html.escape(ref)} created {time_html(created)}</div>'
    )
    body += f'<aside aria-label="Branches">{branch_links}</aside>{tabs}'
    body += view_body(repo, query, view, ref, commit, refs, default, error)
    return page(name + " · Git host", body, "../")


def read_chunked(stream: io.BufferedIOBase, limit: int) -> bytes:
    """Read a request body sent with Transfer-Encoding: chunked."""
    parts: list[bytes] = []
    total = 0
    while True:
        size = int(stream.readline().split(b";", 1)[0].strip() or b"0", 16)
        if size == 0:
            while stream.readline().strip():
                pass
            return b"".join(parts)
        total += size
        if total > limit:
            raise ValueError("body too large")
        parts.append(stream.read(size))
        stream.readline()


class Handler(BaseHTTPRequestHandler):
    """Serve the repository browser and git's smart HTTP endpoints."""

    protocol_version = "HTTP/1.1"
    server_version = "git-host"

    def log_message(self, format: str, *args: object) -> None:
        """Write one access log line to stderr."""
        sys.stderr.write(f"{self.address_string()} {format % args}\n")

    def plain(self, status: int, text: str) -> None:
        """Send a plain text response."""
        data = text.encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def html(self, status: int, text: str) -> None:
        """Send an HTML response."""
        data = text.encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def json_response(self, status: int, payload: object) -> None:
        """Send a JSON response."""
        data = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def redirect(self, location: str) -> None:
        """Send a 303 redirect to location."""
        self.send_response(303)
        self.send_header("Location", location)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_GET(self) -> None:
        """Handle a GET request."""
        self.handle_request(b"")

    def read_body(self) -> bytes | None:
        """Read the request body, sending 413 on invalid or oversized payloads."""
        try:
            if "chunked" in (self.headers.get("Transfer-Encoding") or "").lower():
                return read_chunked(self.rfile, MAX_BODY)
            length = int(self.headers.get("Content-Length") or 0)
            if length < 0 or length > MAX_BODY:
                raise ValueError("body too large")
            return self.rfile.read(length)
        except ValueError:
            self.close_connection = True
            self.plain(413, "The request body is not valid or too large.\n")
            return None

    def do_POST(self) -> None:
        """Read the request body and handle a POST request."""
        body = self.read_body()
        if body is not None:
            self.handle_request(body)

    def do_PATCH(self) -> None:
        """Read the request body and handle a PATCH request."""
        body = self.read_body()
        if body is not None:
            self.handle_request(body)

    def handle_request(self, body: bytes) -> None:
        """Route a request to the health check, browser, PR API, or git http-backend."""
        path, _, query = self.path.partition("?")
        path = unquote(path)
        if path == "/healthz":
            self.plain(200, "ok\n")
            return
        if path == "/":
            self.repository_list()
            return
        api_match = API_PR_PATH.fullmatch(path)
        if api_match:
            self.handle_pr_api(api_match.group(1), api_match.group(2), api_match.group(3), body)
            return
        match = BROWSE_PATH.fullmatch(path)
        if match and self.command == "GET":
            self.browse(match.group(1), query)
            return
        if match and self.command == "POST":
            self.browse_post(match.group(1), query, body)
            return
        if not REPOSITORY_PATH.fullmatch(path) or ".." in path:
            self.plain(404, "No repository at this path. GET / lists the repositories.\n")
            return
        self.git_backend(path, query, body)

    def repository_list(self) -> None:
        """Send the page that lists all repositories."""
        names = sorted(name for name in os.listdir(DATA) if name.endswith(".git"))
        rows = "".join(f'<tr><td><a href="browse/{html.escape(name, quote=True)}">{html.escape(name)}</a></td></tr>' for name in names)
        self.html(
            200,
            page(
                "Git host",
                "<h1>Repositories</h1><table><thead><tr><th>Name</th></tr></thead><tbody>" + rows + "</tbody></table>",
                home="./",
            ),
        )

    def browse(self, name: str, query: str) -> None:
        """Send the browser page of one repository."""
        repo = os.path.join(DATA, name + ".git")
        if not os.path.isdir(repo):
            self.plain(404, "No such repository.\n")
            return
        try:
            self.html(200, repository_page(repo, name, parse_qs(query), ""))
        except (ValueError, subprocess.CalledProcessError):
            self.plain(404, "No such branch, file, or directory.\n")

    def browse_post(self, name: str, query: str, body: bytes) -> None:
        """Handle HTML form actions (create PR, merge PR, comment on PR)."""
        repo = os.path.join(DATA, name + ".git")
        if not os.path.isdir(repo):
            self.plain(404, "No such repository.\n")
            return
        qs = parse_qs(query)
        form = parse_qs(body.decode("utf-8", "replace"), keep_blank_values=True)
        action = (form.get("action") or [""])[0]
        ref = (qs.get("ref") or [""])[0]
        pr_param = (qs.get("pr") or [""])[0]
        try:
            if action == "create_pr":
                pr = create_pr(
                    repo,
                    (form.get("title") or [""])[0],
                    (form.get("body") or [""])[0],
                    (form.get("head") or [""])[0],
                    (form.get("base") or [""])[0],
                    "",
                )
                self.redirect("?" + urlencode({"view": "pull", "pr": str(pr["number"]), **({"ref": ref} if ref else {})}))
                return
            if action == "merge" and pr_param.isdigit():
                merge_pr(repo, int(pr_param), "")
                self.redirect("?" + urlencode({"view": "pull", "pr": pr_param, **({"ref": ref} if ref else {})}))
                return
            if action == "comment" and pr_param.isdigit():
                comment_pr(repo, int(pr_param), (form.get("body") or [""])[0], "")
                self.redirect("?" + urlencode({"view": "pull", "pr": pr_param, **({"ref": ref} if ref else {})}))
                return
            self.plain(400, "Unknown action.\n")
        except (ValueError, subprocess.CalledProcessError) as exc:
            try:
                self.html(400, repository_page(repo, name, qs, str(exc)))
            except (ValueError, subprocess.CalledProcessError):
                self.plain(400, str(exc) + "\n")

    def dispatch_pr_api(self, repo: str, pr_str: str | None, sub: str | None, payload: dict[str, Any]) -> tuple[int, object]:
        """Execute a pull request JSON API operation and return (status, payload)."""
        if pr_str is None:
            if self.command == "GET":
                return 200, list_prs(repo)
            if self.command == "POST":
                pr = create_pr(
                    repo,
                    payload_str(payload, "title"),
                    payload_str(payload, "body"),
                    payload_str(payload, "head"),
                    payload_str(payload, "base"),
                    payload_str(payload, "created_by"),
                )
                return 201, pr
            return 405, {"error": "Method not allowed"}
        number = int(pr_str)
        if sub is None and self.command == "GET":
            return 200, read_pr(repo, number)
        if sub is None and self.command == "PATCH":
            title = str(payload["title"]) if "title" in payload else None
            pr_body = str(payload["body"]) if "body" in payload else None
            return 200, update_pr(repo, number, title, pr_body)
        if sub == "comments" and self.command == "POST":
            return 201, comment_pr(repo, number, payload_str(payload, "body"), payload_str(payload, "author"))
        if sub == "merge" and self.command == "POST":
            return 200, merge_pr(repo, number, payload_str(payload, "merged_by"))
        return 405, {"error": "Method not allowed"}

    def handle_pr_api(self, name: str, pr_str: str | None, sub: str | None, body: bytes) -> None:
        """Handle JSON pull request API calls."""
        repo = os.path.join(DATA, name + ".git")
        if not os.path.isdir(repo):
            self.json_response(404, {"error": "No such repository"})
            return
        try:
            parsed: object = json.loads(body.decode("utf-8")) if body else {}
            if not isinstance(parsed, dict):
                raise ValueError("JSON object required")
            payload = cast(dict[str, Any], parsed)
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
            self.json_response(400, {"error": str(exc)})
            return
        try:
            status, response_payload = self.dispatch_pr_api(repo, pr_str, sub, payload)
            self.json_response(status, response_payload)
        except ValueError as exc:
            code = 404 if str(exc).startswith("No such") else 400
            self.json_response(code, {"error": str(exc)})

    def backend_env(self, path: str, query: str, body: bytes) -> dict[str, str]:
        """Build the CGI environment for git http-backend."""
        env = {
            "PATH": PATH,
            "HOME": HOME,
            "GIT_PROJECT_ROOT": DATA,
            "GIT_HTTP_EXPORT_ALL": "1",
            "GATEWAY_INTERFACE": "CGI/1.1",
            "REQUEST_METHOD": self.command,
            "PATH_INFO": path,
            "QUERY_STRING": query,
            "CONTENT_TYPE": self.headers.get("Content-Type") or "",
            "CONTENT_LENGTH": str(len(body)),
            "REMOTE_ADDR": self.client_address[0],
            "REMOTE_USER": "anonymous",
        }
        if self.headers.get("Content-Encoding"):
            env["HTTP_CONTENT_ENCODING"] = self.headers["Content-Encoding"]
        if self.headers.get("Git-Protocol"):
            env["GIT_PROTOCOL"] = self.headers["Git-Protocol"]
        return env

    def git_backend(self, path: str, query: str, body: bytes) -> None:
        """Run git http-backend for the request and send its answer."""
        done = subprocess.run(["git", "http-backend"], input=body, env=self.backend_env(path, query, body), capture_output=True)
        if done.stderr:
            sys.stderr.write(done.stderr.decode("utf-8", errors="replace"))
        head, separator, payload = done.stdout.partition(b"\r\n\r\n")
        if not separator:
            head, separator, payload = done.stdout.partition(b"\n\n")
        if not separator:
            self.plain(500, "git http-backend gave no answer.\n")
            return
        status = 200
        headers: list[tuple[str, str]] = []
        for line in head.decode("latin-1").splitlines():
            name, _, value = line.partition(":")
            if name.lower() == "status":
                status = int(value.strip().split(" ", 1)[0])
            elif name and name.lower() != "content-length":
                headers.append((name.strip(), value.strip()))
        self.send_response(status)
        for name, value in headers:
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


def run_seed(script: str) -> bool:
    """Run an optional externally mounted seed script. Return whether one existed."""
    if os.path.isfile(script):
        seed_env = os.environ.copy()
        seed_env["GIT_HOST_SEED"] = os.path.dirname(script) + "/assets"
        subprocess.run(["bash", script], check=True, env=seed_env)
        return True
    return False


def main() -> None:
    """Seed the repositories and serve them until stopped."""
    if not run_seed(SEED_SCRIPT):
        sys.stderr.write(f"git-host starts without seed data; {SEED_SCRIPT} is not mounted\n")
    # The server runs in a pod and must be reachable from other pods, so BIND_HOST configures the listen address.
    server = ThreadingHTTPServer((required_env("BIND_HOST"), int(required_env("PORT"))), Handler)
    server.daemon_threads = True
    sys.stderr.write(f"git-host serves {DATA} on port {server.server_address[1]}\n")
    server.serve_forever()


if __name__ == "__main__":
    main()
