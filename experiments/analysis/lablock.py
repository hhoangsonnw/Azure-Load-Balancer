"""Keep the shared lab locked when a campaign starts a pilot."""
import os
from pathlib import Path
import sys

FD = 9


def pass_fds():
    if os.environ.get("CLOUDADAPT_LAB_LOCK_PID") != str(os.getpid()):
        return ()
    try:
        lock = Path.home() / ".cloudadapt" / "lab.lock"
        return (FD,) if os.path.samestat(os.fstat(FD), lock.stat()) else ()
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
