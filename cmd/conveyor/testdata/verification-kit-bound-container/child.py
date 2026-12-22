"""Bound-container exercise child. It records its environment beside the
Docker socket, reads the container, and for the seed operation signals
dispatching, runs one transaction through container exec, and signals
completion with the container ID only when the second reading shows the same
ID, running state, start time and port map, with the bound port still
published on loopback. A first reading that does not match gets no dispatch.
Every other declared operation is signalled without a provider call.
With the argument --remove it first asks docker to remove the container,
which the stand-in refuses. With --exec-target <id> it runs the transaction
against that ID instead (a negative control for a wrong exec target).
With --status it also reads the stack status after the first reading. That
read, like docker info and the container reading, needs no operation."""
import datetime
import json
import os
import subprocess
import sys
import urllib.request

sys.dont_write_bytecode = True  # keep the checkout clean
import reading  # noqa: E402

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


subprocess.run(["docker", "info"], check=True, capture_output=True)
if "--remove" in sys.argv[1:]:
    subprocess.run(["docker", "rm", container], check=True)
try:
    before = reading.read()
except reading.ReadingError as error:
    sys.exit(f"{error}; no operation was dispatched")
if "--status" in sys.argv[1:]:
    subprocess.run(["supabase", "status"], check=True, capture_output=True)
for step in sorted(channel["operations"]):
    if step != "seed":
        if signal("operation.dispatching", step).get("DispatchAuthorized"):
            signal("operation.completed", step)
        continue
    if not signal("operation.dispatching", step).get("DispatchAuthorized"):
        sys.exit("dispatch was not durably authorized")
    status = subprocess.run(["docker", "container", "exec", exec_target, "psql", "--marker", os.environ["CONVEYOR_KIT_ATTEMPT_DIR"]]).returncode
    try:
        after = reading.read()
    except reading.ReadingError as error:
        sys.exit(f"{error}; the operation is not completed")
    if status != 0:
        sys.exit("transaction outcome unknown")
    if after != before:
        sys.exit("bound container pg: the container changed during the operation")
    signal("operation.completed", step, container)
