"""Container reading shared by child.py and reconcile.py. It only reads: one
docker container inspect by the bound full ID, with the delivered environment.
Importing it does nothing."""
import ipaddress
import json
import os
import subprocess
from urllib.parse import urlsplit


class ReadingError(Exception):
    """The record is not the bound container in a usable state."""


def address(text):
    """The parsed IP address, an IPv4-mapped one as IPv4, or None."""
    try:
        ip = ipaddress.ip_address(text)
    except ValueError:
        return None
    return getattr(ip, "ipv4_mapped", None) or ip


def publishes(ports, database):
    """Whether a TCP port is published at the bound database address and port,
    or at the unspecified address of the same family, as the runner checks."""
    target = urlsplit(database)
    bound = address(target.hostname or "")
    if bound is None:
        return False
    accepted = (bound, ipaddress.ip_address("0.0.0.0" if bound.version == 4 else "::"))
    return any(
        key.endswith("/tcp") and entry.get("HostPort") == str(target.port) and address(entry.get("HostIp") or "") in accepted
        for key, entries in ports.items()
        for entry in entries or []
    )


def read():
    """One reading of the bound container: ID, running state, start time and
    port map. Raises when the record is not the running bound container, or
    does not publish the bound database address."""
    container = os.environ["CONVEYOR_KIT_BOUND_CONTAINER_PG"]
    result = subprocess.run(["docker", "container", "inspect", container], capture_output=True, text=True)
    if result.returncode != 0:
        raise ReadingError("bound container pg: the container record cannot be read")
    try:
        records = json.loads(result.stdout)
        record, = records
        now = {
            "Id": record["Id"],
            "Running": record["State"]["Running"],
            "StartedAt": record["State"]["StartedAt"],
            "Ports": record["NetworkSettings"]["Ports"],
        }
    except (ValueError, KeyError, TypeError):
        raise ReadingError("bound container pg: the answer is not one complete container record") from None
    if now["Id"] != container:
        raise ReadingError("bound container pg: the record carries another ID")
    if now["Running"] is not True:
        raise ReadingError("bound container pg: the container is not running")
    if not now["StartedAt"] or not isinstance(now["Ports"], dict):
        raise ReadingError("bound container pg: the record has no start time or no port map")
    database = os.environ.get("CONVEYOR_KIT_BINDING_PG")
    if database and not publishes(now["Ports"], database):
        raise ReadingError("bound container pg: the container does not publish the bound loopback port")
    return now
