"""Observation-only reconciliation entrypoint: reads whether the seed
transaction of one attempt committed and prints applied or not_applied.
It reads the container before and after its query. When a reading fails or the
two differ, it prints no observation and exits nonzero.
It changes nothing in the container."""
import json
import os
import subprocess
import sys

sys.dont_write_bytecode = True  # keep the checkout clean
import reading  # noqa: E402

container = os.environ["CONVEYOR_KIT_BOUND_CONTAINER_PG"]
try:
    before = reading.read()
    query = subprocess.run(["docker", "container", "exec", container, "psql", "--query", sys.argv[1]], capture_output=True, text=True)
    after = reading.read()
except reading.ReadingError as error:
    sys.exit(f"{error}; no observation")
query.check_returncode()
if after != before:
    sys.exit("bound container pg: the container changed during the query; no observation")
print(json.dumps({"observation": "applied" if query.stdout.strip() == "1" else "not_applied", "provider_reference": container}))
