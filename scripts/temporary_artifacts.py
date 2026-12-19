"""Common checks for uploaded, disposable sys1 artifacts."""
import hashlib
import os
import re
import stat
from pathlib import Path


def process_paths():
    paths = set()
    for proc in Path("/proc").glob("[0-9]*"):
        try:
            entries = [proc / "cwd", proc / "exe", *(proc / "fd").iterdir()]
            for arg in (proc / "cmdline").read_bytes().split(b"\0"):
                arg = arg.split(b"=", 1)[-1] if arg.startswith(b"-") else arg
                if arg.startswith((b"/opt/openai-login/", b"/tmp/", b"/var/tmp/")):
                    paths.add(Path(os.fsdecode(arg)))
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
        for entry in entries:
            try:
                path = os.readlink(entry)
                if path.startswith(("/opt/openai-login/", "/tmp/", "/var/tmp/")):
                    paths.add(Path(path.removesuffix(" (deleted)")))
            except (FileNotFoundError, ProcessLookupError, PermissionError):
                continue
    return paths


def duplicate_copy(path, expected, *, apply=False):
    if not isinstance(expected, str) or not re.fullmatch(r"[0-9a-f]{64}", expected):
        return False
    parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fd = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
        with os.fdopen(fd, "rb") as handle:
            info = os.fstat(handle.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
                return False
            if hashlib.file_digest(handle, "sha256").hexdigest() != expected:
                return False
        if apply:
            latest = os.stat(path.name, dir_fd=parent, follow_symlinks=False)
            if (latest.st_ino, latest.st_dev, latest.st_ctime_ns) != (info.st_ino, info.st_dev, info.st_ctime_ns):
                return False
            os.unlink(path.name, dir_fd=parent)
        return True
    finally:
        os.close(parent)
