import datetime
import json
import os
import shutil
import sys
import time
import urllib.error
import urllib.request

# A fallback child driven by a mode file the test writes (argv[1]). It records
# the fallback keys it received and its working directory, relays any
# requested evidence, leaves the requested result shape, and exits.
#
# Mode keys: "result" (text to write, or absent), "shape" ("file", "symlink",
# "fifo", "dir", "swap_dir"), "relay" (list of {key, target, method}),
# "touch" (file to create in the checkout), "sleep" (seconds), "exit" (code).
with open(sys.argv[1]) as handle:
    mode = json.load(handle)
if "forbidden_handle" in mode and mode["forbidden_handle"] in os.environ:
    sys.exit("unexpected credential handle")
attempt = os.environ["CONVEYOR_KIT_ATTEMPT_DIR"]
seen = {key: os.environ.get(key) for key in ("CONVEYOR_FALLBACK_BASE", "CONVEYOR_FALLBACK_HEAD", "CONVEYOR_FALLBACK_RESULT")}
seen["cwd"] = os.getcwd()
with open(os.path.join(attempt, "fallback-env.json"), "w") as handle:
    json.dump(seen, handle)

relayed = []
if mode.get("relay"):
    channel = json.loads(os.environ["CONVEYOR_KIT_OPERATIONS"])
    for item in mode["relay"]:
        now = datetime.datetime.now(datetime.timezone.utc).isoformat()
        body = {
            "type": "evidence",
            "key": item["key"],
            "evidence_type": "state_observation",
            "captured_at": now,
            "payload": {"target": item["target"], "method": item["method"], "captured_at": now, "value": {"relayed": item["key"]}},
        }
        request = urllib.request.Request(channel["url"], json.dumps(body).encode(), {"Content-Type": "application/json", "X-Conveyor-Kit-Nonce": channel["nonce"]})
        try:
            with urllib.request.urlopen(request) as response:
                relayed.append(response.status)
        except urllib.error.HTTPError as error:
            relayed.append(error.code)
    with open(os.path.join(attempt, "fallback-relay.json"), "w") as handle:
        json.dump(relayed, handle)

path = os.environ["CONVEYOR_FALLBACK_RESULT"]
shape = mode.get("shape", "file")
if shape == "file" and "result" in mode:
    with open(path, "w") as handle:
        handle.write(mode["result"])
elif shape == "symlink":
    target = os.path.join(attempt, "elsewhere.json")
    with open(target, "w") as handle:
        handle.write(mode["result"])
    os.symlink(target, path)
elif shape == "fifo":
    os.mkfifo(path)
elif shape == "dir":
    os.mkdir(path)
elif shape == "swap_dir":
    # Replace the result directory with a symlink to another directory that
    # holds a valid result.
    directory = os.path.dirname(path)
    other = directory + ".other"
    os.mkdir(other)
    with open(os.path.join(other, os.path.basename(path)), "w") as handle:
        handle.write(mode["result"])
    shutil.move(directory, directory + ".moved")
    os.symlink(other, directory)

if mode.get("touch"):
    with open(mode["touch"], "w") as handle:
        handle.write("changed")
time.sleep(mode.get("sleep", 0))
sys.exit(mode.get("exit", 0))
