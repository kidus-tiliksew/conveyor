"""Bound-container exercise child. It records its environment beside the
Docker socket, reads the container, and for the seed operation signals
dispatching, runs one transaction through container exec, and signals
completion with the container ID unless the container restarted meanwhile.
A container that is not running on the first reading gets no dispatch.
Every other declared operation is signalled without a provider call.
With the argument --remove it first asks docker to remove the container,
which the stand-in refuses. With --exec-target <id> it runs the transaction
against that ID instead (a negative control for a wrong exec target)."""
import datetime
import json
import os
import subprocess
import sys
import urllib.request

channel = json.loads(os.environ["CONVEYOR_KIT_OPERATIONS"])
state = os.path.dirname(os.environ["DOCKER_HOST"][len("unix://"):])
with open(os.path.join(state, "child-env.json"), "w") as f:
    json.dump(dict(os.environ), f)
container = os.environ["CONVEYOR_KIT_BOUND_CONTAINER_PG"]
exec_target = sys.argv[sys.argv.index("--exec-target") + 1] if "--exec-target" in sys.argv else container


def signal(kind, step, reference=None):
    body = {"type": kind, "step_id": step, "captured_at": datetime.datetime.now(datetime.timezone.utc).isoformat()}
    if reference:
        body["provider_reference"] = reference
    request = urllib.request.Request(channel["url"], json.dumps(body).encode(), {"Content-Type": "application/json", "X-Conveyor-Kit-Nonce": channel["nonce"]})
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.load(response)


def reading():
    out = subprocess.run(["docker", "container", "inspect", container], check=True, capture_output=True, text=True).stdout
    state = json.loads(out)[0].get("State", {})
    return state.get("Running"), state.get("StartedAt")


subprocess.run(["docker", "info"], check=True, capture_output=True)
if "--remove" in sys.argv[1:]:
    subprocess.run(["docker", "rm", container], check=True)
before = reading()
if not before[0]:
    sys.exit("bound container pg: the container is not running; no operation was dispatched")
for step in sorted(channel["operations"]):
    if step != "seed":
        if signal("operation.dispatching", step).get("DispatchAuthorized"):
            signal("operation.completed", step)
        continue
    if not signal("operation.dispatching", step).get("DispatchAuthorized"):
        sys.exit("dispatch was not durably authorized")
    if subprocess.run(["docker", "container", "exec", exec_target, "psql", "--marker", os.environ["CONVEYOR_KIT_ATTEMPT_DIR"]]).returncode != 0:
        sys.exit("transaction outcome unknown")
    if reading() != before:
        sys.exit("container restarted during the operation")
    signal("operation.completed", step, container)
