"""Measure each cumulative change in a single Linux runner."""
import collections
import json
import os
from pathlib import Path
import re
import resource
import subprocess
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
    launch("all", [str(BINARY), "-test.v", "-test.timeout=20m",
                   f"-test.coverprofile={dest}/all.cov"], PACKAGE)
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
        if name == "all":
            results = re.findall(r"^\s*--- (PASS|SKIP|FAIL): (\S+) \(", log, re.M)
            if not results:
                raise RuntimeError(f"empty test group {name}")
            tests.update(results)
            if "Ran 3 of 3 Specs" not in log:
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
                 elapsed_s=durations, package_s=durations["all"],
                 tests=tests.total(), skips=sum(n for (status, _), n in tests.items() if status == "SKIP"),
                 blocks=len(blocks), statements=sum(int(b.split()[-1]) for b in blocks))
    print("RESULT", json.dumps(stats), flush=True)
    (dest / "stats.json").write_text(json.dumps(stats))
    return tests, stats


def main():
    if not os.environ.get("KUBEBUILDER_ASSETS") or os.environ.get("USE_EXISTING_CLUSTER") != "false":
        raise RuntimeError("local envtest required")
    print("CPUs", len(os.sched_getaffinity(0)), Path("/proc/meminfo").read_text().splitlines()[0], flush=True)
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    packages.remove(subprocess.check_output(["go", "list", "./" + str(PACKAGE)], text=True).strip())
    subprocess.run(["go", "test", "-race", "-cover", "-run", "^$", *packages], check=True)

    # These are the PR revisions and their exact Git trees. Rebasing on
    # the squash of #2048 changed only the commit IDs. The benchmark branch
    # contains the same trees and adds the measurement scripts separately.
    revisions = {
        "8ca50f7a7": "487174807f347258b276d621eeef44824c948a4a",
        "9caf2db94": "3f3cd4627eb51300538f2b868edde0c20cbf13db",
        "0983669b2": "63797891534428300a4fba70ee63ced813afed95",
        "6c2fa1338": "a89f089cbe4d69489b328d0556551271270c8845",
    }
    # Balance both the position and the immediately preceding revision.
    orders = [(0, 1, 3, 2), (1, 2, 0, 3), (2, 3, 1, 0), (3, 0, 2, 1)]
    runs = {}
    for index in orders[int(os.environ["TRIAL"]) - 1]:
        name, tree = list(revisions.items())[index]
        subprocess.run(["git", "restore", "--source=" + tree, "--", str(PACKAGE)], check=True)
        subprocess.run(["git", "diff", "--exit-code", tree, "--", str(PACKAGE)], check=True)
        subprocess.run(["go", "test", "-race", "-cover", "-c", "-o", str(BINARY), "./" + str(PACKAGE)], check=True)
        runs[name] = trial(name, packages)

    baseline, *changes = revisions
    before, base_stats = runs[baseline]
    expected = before + collections.Counter({("PASS", "TestAuthorinoGatewayIsolatesRequests"): 1})
    for name in changes:
        cases, stats = runs[name]
        if cases != expected or stats["skips"]:
            raise RuntimeError(f"{name} missing {expected - cases}, additional {cases - expected}, skips {stats['skips']}")
    print("All original cases passed plus one isolation test, no skips")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print("Single process per package, race detector and atomic coverage enabled. Times exclude compilation.\n", file=summary)
        print("| Revision | Package seconds | Saved vs base | Cases |", file=summary)
        print("| --- | ---: | ---: | ---: |", file=summary)
        for name in revisions:
            stats = runs[name][1]
            seconds = stats["package_s"]
            saved = base_stats["package_s"] - seconds
            print(f"| `{name}` | {seconds:.2f} | {saved:.2f} s | {stats['tests']} |", file=summary)


if __name__ == "__main__":
    main()
