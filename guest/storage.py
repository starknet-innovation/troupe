"""storage

The VM's sizes match what its agent declares. Reads request.json:

    {"cpus": 8, "memory_gib": 12, "root_gib": 200, "docker_gib": 50, "runtime_mounts": ["/.msb"]}

The CPUs and memory; the root and Docker disk sizes; a Docker mount only when declared; no host
folder but the VM runtime's own mounts; and no SSH agent socket forwarded from the host.
"""
import json
import os
from pathlib import Path
import subprocess
import sys

GIB = 1024 ** 3


def compute(cpus, memory_gib, meminfo=Path("/proc/meminfo")):
    """The VM has the declared CPUs and memory (the kernel keeps up to 5% of it for itself)."""
    assert os.cpu_count() == cpus, "step=storage class=cpu_count_mismatch"
    total = next(int(line.split()[1]) for line in meminfo.read_text().splitlines() if line.startswith("MemTotal:"))
    declared = memory_gib * 1024 * 1024  # KiB
    assert declared * 0.95 <= total <= declared, "step=storage class=memory_mismatch"


def check(root_gib, docker_gib, runtime_mounts=()):
    """runtime_mounts are the VM runtime's own host mounts (microsandbox's /.msb, which holds
    the VM's root filesystem and its CA): expected, and never the agent's files."""
    devices = json.loads(subprocess.check_output(
        ["lsblk", "-b", "-d", "-J", "-o", "NAME,SIZE,RO,TYPE"], text=True))["blockdevices"]
    writable = sorted(int(d["size"]) for d in devices
                      if d["type"] == "disk" and not d["ro"] and int(d["size"]) > 0)
    expected = sorted([root_gib * GIB] + ([docker_gib * GIB] if docker_gib else []))
    assert writable == expected, "step=storage class=device_capacity_mismatch"
    root_stat = os.statvfs("/")
    root_capacity = root_stat.f_frsize * root_stat.f_blocks
    assert root_gib * GIB * 0.9 < root_capacity <= root_gib * GIB, "step=storage class=root_filesystem_size_mismatch"
    if docker_gib:
        assert os.path.ismount("/var/lib/docker"), "step=storage class=docker_mount_missing"
        docker_stat = os.statvfs("/var/lib/docker")
        assert docker_gib * GIB * 0.9 < docker_stat.f_frsize * docker_stat.f_blocks <= docker_gib * GIB, \
            "step=storage class=docker_filesystem_size_mismatch"
    else:
        assert not Path("/var/run/docker.sock").exists(), "step=storage class=unexpected_docker_socket"
        assert not os.path.ismount("/var/lib/docker"), "step=storage class=unexpected_docker_mount"
    host_directories = []
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        left, right = line.split(" - ", 1)
        target = left.split()[4].replace("\\040", " ")
        if right.split()[0] == "virtiofs" and Path(target).is_dir() and target not in runtime_mounts:
            host_directories.append(target)
    assert not host_directories, "step=storage class=unexpected_host_directory_mount"
    assert Path("/home/agent/workspace").is_dir(), "step=storage class=workspace_missing"
    ssh_socket = os.environ.get("SSH_AUTH_SOCK")
    assert not (ssh_socket and Path(ssh_socket).exists()), "step=storage class=ssh_agent_socket_present"
    return {"step": "storage", "status": "passed", "root_gib": root_gib, "docker_gib": docker_gib}


def main(argv, request=None):
    if argv:
        print("usage: storage", file=sys.stderr)
        return 2
    if request is None:
        request = json.loads((Path(__file__).resolve().parent / "request.json").read_text())
    try:
        compute(request["cpus"], request["memory_gib"])
        result = check(request["root_gib"], request["docker_gib"],
                       runtime_mounts=tuple(request.get("runtime_mounts", ())))
    except AssertionError as error:
        # The message is `step=storage class=NAME`; report only the class.
        print(json.dumps({"step": "storage", "status": "failed", "class": str(error).rpartition("class=")[2]}))
        return 1
    print(json.dumps(result))
    return 0
