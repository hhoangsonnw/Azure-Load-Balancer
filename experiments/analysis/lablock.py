"""Keep the shared lab locked when a campaign starts a pilot."""
import fcntl
import os
from pathlib import Path
import sys

FD = 9


def pass_fds():
    if os.environ.get("CLOUDADAPT_LAB_LOCK_PID") != str(os.getpid()):
        return ()
    try:
        lock = Path.home() / ".cloudadapt" / "lab.lock"
        probe = os.open(lock, os.O_RDWR | os.O_NOFOLLOW)
        try:
            if not os.path.samestat(os.fstat(FD), os.fstat(probe)):
                return ()
            try:
                fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                fcntl.flock(FD, fcntl.LOCK_EX | fcntl.LOCK_NB)
                return (FD,)
            return ()
        finally:
            os.close(probe)
    except OSError:
        return ()


def hold(kind):
    if pass_fds():
        return
    os.environ.pop("CLOUDADAPT_LAB_LOCK_PID", None)
    driver = Path(sys.modules["__main__"].__file__).resolve()
    helper = Path(__file__).resolve().parents[1] / "lab-lock.sh"
    os.execvp("bash", [
        "bash", "-c", 'source "$1" || exit; shift; hold_lab "$@"',
        "lab-lock", str(helper), kind, sys.executable, str(driver), *sys.argv[1:],
    ])
