"""Measure both controller test schedules in a single Linux runner."""
import collections
import json
import os
from pathlib import Path
import re
import resource
import subprocess
import sys
import time

PACKAGE = Path("pkg/controller/maas")
ENVTEST = (
    r"^Test(MaaSControllerSpecs|AITenantReconcile_GatewayClaimedAfterMoveEnvtest|"
    r"GatewayClaimProtectsDelayedLegacyDelete|MaaSAuthPolicyReconciler_"
    r"(GatewayPolicy|OIDCIdentityMode)Events|LifecycleReconciler_"
    r"(MaasAPILokiUpgrade|PortalCopyReplacement)Envtest)$"
)
OUT = Path(os.environ["RUNNER_TEMP"]) / "controller-times"
OUT.mkdir(exist_ok=True)
BINARY = OUT / "maas.test"
PAGES = os.sysconf("SC_PAGE_SIZE")


def rss(roots):
    # The sum includes etcd, kube-apiserver and other descendants. Shared
    # pages can be counted more than once.
    children = collections.defaultdict(list)
    sizes = {}
    for stat in Path("/proc").glob("[0-9]*/stat"):
        try:
            fields = stat.read_text().rsplit(")", 1)[1].split()
            pid = int(stat.parent.name)
            children[int(fields[1])].append(pid)
            sizes[pid] = int(fields[21]) * PAGES
        except (OSError, UnicodeError):
            continue
    seen = set()
    todo = list(roots)
    while todo:
        pid = todo.pop()
        if pid not in seen:
            seen.add(pid)
            todo.extend(children[pid])
    return sum(sizes.get(pid, 0) for pid in seen)


def cpu():
    usage = resource.getrusage(resource.RUSAGE_CHILDREN)
    return usage.ru_utime + usage.ru_stime


def profile(files, output):
    counts = collections.Counter()
    for path in files:
        header, *rows = path.read_text().splitlines()
        if header != "mode: atomic" or not rows:
            raise RuntimeError(f"invalid profile {path}")
        for row in rows:
            block, hits = row.rsplit(" ", 1)
            counts[block] += int(hits)
    with output.open("w") as merged:
        print("mode: atomic", file=merged)
        for block, count in counts.items():
            print(block, count, file=merged)
    return {k for k, n in counts.items() if n and "/pkg/controller/maas/" in k}


def trial(mode, other_packages):
    dest = OUT / mode
    dest.mkdir()
    tests = collections.Counter()
    processes = {}
    durations = {}
    start_cpu = cpu()
    start = time.monotonic()

    def launch(name, cmd, cwd="."):
        with (dest / f"{name}.log").open("w") as log:
            processes[name] = subprocess.Popen(cmd, cwd=cwd, stdout=log, stderr=subprocess.STDOUT)

    launch("module", ["go", "test", "-count=1", "-race", "-timeout=20m",
                      f"-coverprofile={dest}/module.cov", *other_packages])
    groups = {"env": ["-test.run=" + ENVTEST], "other": ["-test.skip=" + ENVTEST]} if mode == "split" else {"all": []}
    for name, flags in groups.items():
        launch(name, [str(BINARY), "-test.v", "-test.timeout=20m",
                      f"-test.coverprofile={dest}/{name}.cov", *flags], PACKAGE)
    peak = 0
    while len(durations) < len(processes):
        peak = max(peak, rss(p.pid for p in processes.values()))
        for name, proc in processes.items():
            if name not in durations and proc.poll() is not None:
                durations[name] = round(time.monotonic() - start, 2)
        if len(durations) < len(processes):
            time.sleep(0.25)
    for name, proc in processes.items():
        log = (dest / f"{name}.log").read_text(errors="replace")
        if proc.returncode:
            print(log[-3000:])
            raise RuntimeError(f"{name} exited with {proc.returncode}")
        if name in groups:
            results = re.findall(r"^\s*--- (PASS|SKIP|FAIL): (\S+) \(", log, re.M)
            if not results:
                raise RuntimeError(f"empty test group {name}")
            tests.update(results)
            if name in ("env", "all") and "Ran 3 of 3 Specs" not in log:
                raise RuntimeError("envtest specs did not run")
    if len([case for status, case in tests if status == "PASS" and re.fullmatch(ENVTEST, case)]) != 7:
        raise RuntimeError("missing envtest group")
    coverage = dest / "coverage.out"
    blocks = profile([dest / f"{name}.cov" for name in processes], coverage)
    if not blocks:
        raise RuntimeError("missing package coverage")
    subprocess.run(["go", "tool", "cover", "-html=" + str(coverage), "-o", str(dest / "coverage.html")], check=True)
    stats = dict(mode=mode, total_s=round(time.monotonic() - start, 2),
                 cpu_s=round(cpu() - start_cpu, 2), peak_rss_mib=round(peak / 2**20),
                 elapsed_s=durations, package_s=max(durations[name] for name in groups),
                 tests=tests.total(), skips=sum(n for (status, _), n in tests.items() if status == "SKIP"),
                 blocks=len(blocks), statements=sum(int(b.split()[-1]) for b in blocks))
    print("RESULT", json.dumps(stats), flush=True)
    (dest / "stats.json").write_text(json.dumps(stats))
    return tests, blocks


def main():
    if not os.environ.get("KUBEBUILDER_ASSETS") or os.environ.get("USE_EXISTING_CLUSTER") != "false":
        raise RuntimeError("local envtest required")
    print("CPUs", len(os.sched_getaffinity(0)), Path("/proc/meminfo").read_text().splitlines()[0], flush=True)
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    packages.remove(subprocess.check_output(["go", "list", "./" + str(PACKAGE)], text=True).strip())
    start = time.monotonic()
    subprocess.run(["go", "test", "-race", "-cover", "-c", "-o", str(BINARY), "./" + str(PACKAGE)], check=True)
    subprocess.run(["go", "test", "-race", "-cover", "-run", "^$", *packages], check=True)
    print("Build and warm up", round(time.monotonic() - start, 2), flush=True)
    runs = {mode: trial(mode, packages) for mode in sys.argv[1:]}
    if "single" in runs and "split" in runs:
        single, first = runs["single"]
        split, second = runs["split"]
        if single != split:
            raise RuntimeError(f"missing {single - split}, additional {split - single}")
        print("Same test names and results", single.total())
        for label, blocks in (("single only", first - second), ("split only", second - first)):
            print(label, len(blocks), [b.rsplit("/", 1)[-1] for b in sorted(blocks)][:24])


if __name__ == "__main__":
    main()
