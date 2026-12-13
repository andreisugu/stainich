#!/usr/bin/env python3
"""On-demand worker trigger with hysteresis.

Polls the Stainich queue and only lets a worker run while there is enough work to
justify it:

    queued >= --high   -> start the worker (or fire the wake notification)
    queued <= --low    -> stop it (only once the worker has nothing claimed)

Hysteresis (high > low) is what keeps a GPU/Colab session from flapping on and
off around a single threshold.

Two modes:
  --local   runs the worker as a child process and stops it when the queue drains
  notify    (default) never starts anything; POSTs to --notify-url (ntfy, Slack,
            Telegram bot, or any webhook) so YOU open the Colab notebook. Google
            Colab has no API to start a runtime, so a push is the honest trigger.

Examples
  # PC/laptop: keep nothing running until 25 worth of work piles up
  python ondemand.py --url http://stainich.example:2283 --key-file ~/.config/stainich/worker.key \
      --type ocr --high 25 --low 3 --cooldown 120 \
      --local ".venv/bin/python ocr/worker.py --drain --poll 2"

  # Colab: ping my phone with the notebook link instead of waking anything
  python ondemand.py --type clip --high 100 --low 10 \
      --notify-url https://ntfy.sh/my-stainich-topic \
      --message "CLIP queue has {queued} items: https://colab.research.google.com/drive/..."

Exit codes: 0 normal, 2 usage/config error.
"""

import argparse
import json
import os
import shlex
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request


def log(msg):
    print(f"[ondemand {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


def queue_depth(base, key, job_type):
    req = urllib.request.Request(
        f"{base.rstrip('/')}/api/jobs/depth?type={job_type}", headers={"x-api-key": key}
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        payload = json.loads(resp.read() or b"{}")
    for row in payload.get("types", []):
        if row.get("type") == job_type:
            return int(row.get("queued", 0)), int(row.get("claimed", 0))
    return 0, 0


def notify(url, message):
    data = message.encode("utf-8")
    req = urllib.request.Request(url, data=data, method="POST",
                                 headers={"Title": "Stainich worker", "Content-Type": "text/plain"})
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            log(f"notified ({resp.status})")
    except urllib.error.HTTPError as e:
        log(f"notify failed: HTTP {e.code}")
    except Exception as e:
        log(f"notify failed: {e}")


def colab_vpn_command(prefix, args, session):
    """Provision → upload → join the network → run the worker → release.

    Secrets are uploaded as files rather than passed on the command line: argv is
    world-readable on the VM and may end up in the CLI's own logs. The join script
    stays outside this tree because it is deployment-specific.
    """
    # --drain is what makes a woken session release itself; only add it when the
    # operator's own args do not already carry it.
    worker_args = args.colab_args if "--drain" in args.colab_args else f"--drain {args.colab_args}"
    steps = [
        [*prefix, "new", *(["--gpu", args.colab_gpu] if args.colab_gpu else []),
         "--session", session],
        [*prefix, "upload", "-s", session, os.path.abspath(args.colab_vpn_key_file), "/content/.vpnkey"],
        [*prefix, "upload", "-s", session, os.path.abspath(args.key_file), "/content/.workerkey"],
        [*prefix, "upload", "-s", session, os.path.abspath(args.colab_script), "/content/worker.py"],
        [*prefix, "exec", "-s", session, "-f", os.path.abspath(args.colab_vpn_script), "--timeout", "0",
         "--env", f"STAINICH_URL={args.url}",
         "--env", "WORKER=/content/worker.py",
         "--env", "WORKER_KEY_FILE=/content/.workerkey",
         "--env", "VPN_KEY_FILE=/content/.vpnkey",
         "--env", f"WORKER_ARGS={worker_args}"],
    ]
    pipeline = " && ".join(shlex.join(step) for step in steps)
    release = shlex.join([*prefix, "stop", "-s", session])
    # A crashed earlier run can leave the session behind, which breaks the next
    # `new`, so clear it first (best effort) and always release afterwards. The
    # caller runs this through shlex.split + Popen without a shell, so it has to be
    # wrapped in `bash -lc` instead of emitting raw `&&` (which would otherwise
    # arrive as arguments to the first command).
    script = f"{release} >/dev/null 2>&1; {pipeline}; rc=$?; {release}; exit $rc"
    return shlex.join(["bash", "-lc", script])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default=os.getenv("STAINICH_URL")
                                     or os.getenv("PICLITE_URL") or "http://stainich.example:2283")
    ap.add_argument("--key", default=os.getenv("STAINICH_KEY") or os.getenv("PICLITE_KEY") or "")
    ap.add_argument("--key-file", default=os.getenv("STAINICH_KEY_FILE") or os.getenv("PICLITE_KEY_FILE") or "")
    ap.add_argument("--type", required=True, help="job type to watch: face, face-embed, ocr, clip")
    ap.add_argument("--high", type=int, default=25, help="queued jobs needed before waking")
    ap.add_argument("--low", type=int, default=3, help="queued jobs at which to stop (must be < high)")
    ap.add_argument("--cooldown", type=int, default=60, help="seconds between queue polls")
    ap.add_argument("--local", default="", help="command to run as the worker (empty = notify mode)")
    ap.add_argument("--notify-url", default=os.getenv("NOTIFY_URL", ""),
                    help="webhook to POST when waking (ntfy/Slack/Telegram/any)")
    ap.add_argument("--message", default="Stainich {type} queue has {queued} items — time to wake the worker",
                    help="notification text; {type} and {queued} are substituted")
    ap.add_argument("--max-run", type=int, default=0,
                    help="hard stop for a local worker after N seconds (0 = no limit)")
    ap.add_argument("--colab-gpu", default="",
                    help="wake a Colab runtime with `colab run --gpu <this>` (e.g. T4, A100)")
    ap.add_argument("--colab-cpu", action="store_true",
                    help="use a CPU-only session instead of a GPU: OCR and face detection "
                         "need no accelerator, and CPU runtimes do not spend compute units")
    ap.add_argument("--colab-script", default="workers/clip/worker.py",
                    help="script `colab run` executes on the GPU VM (must accept the worker flags)")
    ap.add_argument("--colab-args", default="--poll 2 --batch 4 --lease 900",
                    help="extra args forwarded to the script on the VM")
    ap.add_argument("--min-ccu", type=float, default=0.0,
                    help="skip waking when the Colab compute-unit balance is below this")
    ap.add_argument("--colab-auth", default=os.getenv("COLAB_AUTH", ""),
                    help="colab global auth strategy: \"adc\" for headless VMs (default: the CLI's oauth2 + keyring)")
    ap.add_argument("--colab-public-url", default=os.getenv("STAINICH_PUBLIC_URL", ""),
                    help="URL the Colab VM must use to reach this server; a fresh Colab "
                         "VM is on the public internet and cannot route to a private mesh-VPN "
                         "or LAN address, so waking is refused until this is set")
    ap.add_argument("--colab-vpn-script", default=os.getenv("COLAB_VPN_SCRIPT", ""),
                    help="local script executed on the VM to join the private network "
                         "(alternative to --colab-public-url; keep it outside this tree "
                         "because it is deployment-specific)")
    ap.add_argument("--colab-vpn-key-file", default=os.getenv("COLAB_VPN_KEY_FILE", ""),
                    help="network join secret, uploaded to the VM as a file (never argv)")
    ap.add_argument("--colab-session", default=os.getenv("COLAB_SESSION", ""),
                    help="Colab session name to create and reuse (default: stainich-<type>)")
    ap.add_argument("--once", action="store_true",
                    help="single evaluation then exit; a woken worker is still run to "
                         "completion first (for systemd timers/cron)")
    ap.add_argument("--dry-run", action="store_true", help="never start/stop, only log decisions")
    args = ap.parse_args()

    if args.high <= args.low:
        log("--high must be greater than --low (hysteresis)")
        return 2
    key = args.key
    if args.key_file:
        with open(args.key_file, encoding="utf-8") as f:
            key = f.read().strip()
    if not key:
        log("no API key: set STAINICH_KEY or STAINICH_KEY_FILE")
        return 2
    colab_prefix = ["colab"] + (["--auth", args.colab_auth] if args.colab_auth else [])
    colab_blocked = ""
    if (args.colab_gpu or args.colab_cpu) and not args.local:
        vpn_ready = bool(
            args.colab_vpn_script and args.colab_vpn_key_file
            and os.path.isfile(args.colab_vpn_script) and os.path.isfile(args.colab_vpn_key_file)
        )
        # Renting a T4 the worker cannot talk to is pure waste, so every path below
        # refuses up front and says why instead of waking into a connect timeout.
        if vpn_ready and not args.key_file:
            colab_blocked = (
                "refusing to wake Colab: mesh-VPN mode uploads the worker key as a file, "
                "so pass --key-file instead of --key."
            )
            log(colab_blocked)
        elif vpn_ready:
            # `colab new` + `exec -f <join script>`: the script joins the private
            # network on the VM, then runs the worker as a child (a child matters:
            # the worker re-execs itself after pip-installing, which would kill a
            # Colab kernel if it ran in-process).
            session = args.colab_session or f"stainich-{args.type}"
            args.local = colab_vpn_command(colab_prefix, args, session)
            log(f"colab backend armed over mesh VPN (session {session}): {args.local}")
        elif args.colab_public_url and args.colab_gpu:
            # `colab run` provisions a fresh VM, runs the local script, then releases
            # the VM — it blocks until the script exits, and the script exits when
            # the queue drains via --drain.
            script = os.path.abspath(args.colab_script)
            colab_cmd = shlex.join(colab_prefix + [
                "run", "--gpu", args.colab_gpu, script,
                "--url", args.colab_public_url, "--drain", *shlex.split(args.colab_args),
            ])
            args.local = colab_cmd
            log(f"colab backend armed: {colab_cmd}")
        else:
            missing = []
            if args.colab_vpn_script and not os.path.isfile(args.colab_vpn_script):
                missing.append(f"join script {args.colab_vpn_script}")
            if args.colab_vpn_key_file and not os.path.isfile(args.colab_vpn_key_file):
                missing.append(f"join key {args.colab_vpn_key_file}")
            colab_blocked = (
                f"refusing to wake Colab: a fresh Colab VM is on the public internet and "
                f"cannot reach {args.url}. Pass --colab-public-url (or STAINICH_PUBLIC_URL) "
                f"for a reachable URL, or --colab-vpn-script + --colab-vpn-key-file to join "
                f"the private network from the VM."
            )
            if missing:
                colab_blocked += " Missing: " + ", ".join(missing) + "."
            log(colab_blocked)

    if not args.local and not args.notify_url and not colab_blocked:
        log("nothing to do: pass --local CMD or --notify-url URL")
        return 2

    running = True

    def stop(_signum, _frame):
        nonlocal running
        running = False

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    worker = None
    worker_started = 0.0
    last_notify = 0.0

    def ccu_balance():
        """Best-effort compute-unit balance from `colab usage` (None when unknown)."""
        if args.min_ccu <= 0 or not args.colab_gpu:
            return None
        try:
            out = subprocess.run(colab_prefix + ["usage"], capture_output=True, text=True, timeout=60).stdout
        except Exception as e:
            log(f"colab usage failed: {e}")
            return None
        nums = [float(n.replace(",", "")) for n in __import__("re").findall(r"\d[\d,]*\.?\d*", out)]
        return max(nums) if nums else None

    def stop_worker(reason):
        nonlocal worker
        if worker is None:
            return
        log(f"stopping worker ({reason})")
        if args.dry_run:
            worker = None
            return
        worker.terminate()
        try:
            worker.wait(timeout=20)
        except subprocess.TimeoutExpired:
            worker.kill()
        worker = None

    while running:
        try:
            queued, claimed = queue_depth(args.url, key, args.type)
        except Exception as e:
            log(f"depth poll failed: {e}")
            queued, claimed = 0, 0

        alive = worker is not None and worker.poll() is None
        if worker is not None and not alive:
            log("worker exited on its own")
            worker = None

        if alive and args.max_run and time.time() - worker_started > args.max_run:
            stop_worker(f"max-run {args.max_run}s")

        log(f"queue {args.type}: queued={queued} claimed={claimed} worker={'on' if alive else 'off'}")

        if not alive and queued >= args.high:
            if colab_blocked:
                log("queue is over the wake threshold but no Colab backend is armed; "
                    "not spending compute units")
                if args.once:
                    return 0
                time.sleep(max(5, args.cooldown))
                continue
            if args.colab_gpu or args.colab_cpu:
                balance = ccu_balance()
                if balance is not None and balance < args.min_ccu:
                    log(f"skipping wake: compute-unit balance {balance} < {args.min_ccu}")
                    if args.once:
                        return 0
                    time.sleep(max(5, args.cooldown))
                    continue
            if args.local:
                log(f"waking worker: {queued} >= {args.high}")
                if not args.dry_run:
                    worker = subprocess.Popen(shlex.split(args.local))
                worker_started = time.time()
            elif args.notify_url and (time.time() - last_notify) > max(60, args.cooldown * 5):
                notify(args.notify_url, args.message.format(type=args.type, queued=queued))
                last_notify = time.time()

        if alive and queued <= args.low and claimed == 0:
            stop_worker(f"queue drained ({queued} <= {args.low})")

        if args.once:
            # A timer runs this unit as a oneshot: returning here would kill the
            # worker with the unit's cgroup, so a woken worker must be supervised
            # to completion — that single evaluation *is* the whole GPU session.
            if worker is not None:
                log("waiting for the woken worker to finish (--once)")
                try:
                    worker.wait()
                finally:
                    stop_worker("once finished")
            return 0
        time.sleep(max(5, args.cooldown))

    stop_worker("shutdown")
    if (args.colab_gpu or args.colab_cpu) and not args.dry_run:
        # Terminating `colab run` may leave the VM to be reaped by the backend;
        # an explicit stop releases it immediately when a session lingers.
        try:
            subprocess.run(colab_prefix + ["stop"], capture_output=True, timeout=120)
        except Exception:
            pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
