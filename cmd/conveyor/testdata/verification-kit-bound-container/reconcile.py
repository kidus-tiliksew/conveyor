"""Observation-only reconciliation entrypoint: reads whether the seed
transaction of one attempt committed and prints applied or not_applied.
It changes nothing in the container."""
import json
import os
import subprocess
import sys

container = os.environ["CONVEYOR_KIT_BOUND_CONTAINER_PG"]
out = subprocess.run(["docker", "container", "exec", container, "psql", "--query", sys.argv[1]], check=True, capture_output=True, text=True).stdout
print(json.dumps({"observation": "applied" if out.strip() == "1" else "not_applied", "provider_reference": container}))
