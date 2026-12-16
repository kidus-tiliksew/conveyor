import datetime
import json
import os
import sys
import time
import urllib.request

# Relays one state_observation under the fixed key "observation" whose payload
# holds this attempt's safe marker input and its sensitive input, prints both,
# and waits until argv[2] names as many files as argv[3] in the directory
# argv[1], after adding its own, so two attempts provably overlap.
# argv: the sensitive input name, the rendezvous directory, the attempt count.
secret_name, rendezvous, count = sys.argv[1], sys.argv[2], int(sys.argv[3])
inputs = json.loads(os.environ["CONVEYOR_KIT_INPUTS"])
marker, secret = inputs["marker"], inputs[secret_name]
open(os.path.join(rendezvous, marker), "w").close()
for _ in range(200):
    if len(os.listdir(rendezvous)) >= count:
        break
    time.sleep(0.05)

channel = json.loads(os.environ["CONVEYOR_KIT_OPERATIONS"])
now = datetime.datetime.now(datetime.timezone.utc).isoformat()
body = {
    "type": "evidence",
    "key": "observation",
    "evidence_type": "state_observation",
    "captured_at": now,
    "payload": {"target": "fixture", "method": "read", "captured_at": now, "value": {"marker": marker, "note": secret}},
}
request = urllib.request.Request(
    channel["url"],
    json.dumps(body).encode(),
    {"Content-Type": "application/json", "X-Conveyor-Kit-Nonce": channel["nonce"]},
)
with urllib.request.urlopen(request) as response:
    state = json.load(response).get("state")
print("marker", marker, "secret", secret)
sys.exit(0 if state == "recorded" else 3)
