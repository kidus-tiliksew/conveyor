"""Deterministic tests for owned validation fixture lifecycle and diagnostics."""

import base64
import contextlib
import hashlib
import hmac
import io
import json
import os
from pathlib import Path
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import Mock, patch
from urllib.parse import quote

import validate_compose_isolation as compose_isolation
import validation_fixtures as fixtures
import validation_resources as resources


def _alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    stat = Path(f"/proc/{pid}/stat")
    return not stat.exists() or stat.read_text().rsplit(")", 1)[1].split()[0] != "Z"


class FixtureTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.config = {
            "backend": "postgres",
            "url_env": "ROOT_URL",
            "prepared_url_env": "CONVEYOR_TEST_DATABASE_URL",
            "external_network_env": "EXTERNAL_NETWORK",
            "database_prefix": "conveyor",
            "minimum_free_bytes": 1,
            "timeout": "1s",
        }
        self.env = {"ROOT_URL": "postgres://user:private@127.0.0.1:5432/conveyor_test?sslmode=disable"}
        self.calls = []
        # Invocation inventories and temporary children stay inside the fixture.
        isolation = patch.dict(os.environ, {
            "XDG_STATE_HOME": str(self.root / "state"),
            resources.TMP_ROOT: str(self.root / "cache"),
            resources.ALLOW_RAM_TMP: "1",
        })
        isolation.start()
        self.addCleanup(isolation.stop)
        os.environ.pop(resources.BINDING, None)

    def completed(self, argv, env, capture=True):
        self.calls.append((list(argv), dict(env)))
        if "incarnation" in argv:
            return subprocess.CompletedProcess(argv, 0, json.dumps({"incarnation": "16384"}), "")
        if "probe" in argv:
            database = fixtures._database_from_dsn(self.config["backend"], env[self.config["prepared_url_env"]])
            return subprocess.CompletedProcess(argv, 0, json.dumps({
                "identity": self.config["backend"], "version": "test",
                "configuration": "127.0.0.1:5432", "instance": database,
            }), "")
        return subprocess.CompletedProcess(argv, 0, "", "")

    @staticmethod
    def option(argv, name):
        return argv[argv.index(name) + 1]

    def run_owned_fixture(self, name, backend, client, timeout=()):
        """Run the real parser and lifecycle around a real gate command."""
        self.calls = []
        self.config.update(backend=backend)
        dsn = {"postgres": self.env["ROOT_URL"],
               "singlestore": "root:private@tcp(127.0.0.1:3306)/conveyor_test"}[backend]
        state, marker = self.root / name, self.root / (name + "-gate-ran")
        with patch.dict(os.environ, {"ROOT_URL": dsn}), patch.object(fixtures, "_run", side_effect=client):
            status = fixtures.main([
                "run", "--task", name, "--backend", backend, "--url-env", "ROOT_URL",
                "--prepared-url-env", self.config["prepared_url_env"], "--state", str(state),
                "--minimum-free-bytes", "1", *timeout, "--", "touch", str(marker),
            ])
        self.assertTrue(marker.exists(), "the gate command did not run")
        phases = [json.loads(line) for line in (state / "phases.jsonl").read_text().splitlines()]
        return status, state, phases

    def fixture_database(self, name):
        """Return the one database entry of the run's inventory, as stored now."""
        root = self.root / "state" / "conveyor" / name / "invocations"
        inventory = resources.load_inventory(next(root.iterdir()))
        entry, = [entry for entry in inventory["resources"] if entry["kind"] == "database"]
        return entry

    def test_owned_drop_budget_matrix(self):
        rows = (
            ("postgres-default", "postgres", (), "20s", "60s"),
            ("postgres-explicit-short", "postgres", ("--timeout", "1s"), "1s", "1s"),
            ("postgres-explicit-default", "postgres", ("--timeout", "20s"), "20s", "20s"),
            ("singlestore-default", "singlestore", (), "20s", "20s"),
            ("singlestore-explicit-short", "singlestore", ("--timeout", "1s"), "1s", "1s"),
        )
        for name, backend, timeout, normal, drop in rows:
            with self.subTest(row=name):
                sealed = []

                def client(argv, env, capture=True):
                    if "drop" in argv:
                        sealed.append(self.fixture_database(name))
                    return self.completed(argv, env, capture)

                with patch.object(resources, "drop_database") as fallback:
                    status, state, phases = self.run_owned_fixture(name, backend, client, timeout)
                # Only PostgreSQL has an incarnation to read.
                incarnation = [("incarnation", normal)] if backend == "postgres" else []
                self.assertEqual([(self.option(call, "--action"), self.option(call, "--timeout"))
                                  for call, _ in self.calls],
                                 [("create", normal), *incarnation, ("probe", normal), ("probe", normal), ("drop", drop)])
                self.assertEqual(status, 0)
                self.assertIn(("teardown", "success"), [(p["phase"], p["outcome"]) for p in phases])
                owner = json.loads((state / "ownership.json").read_text())
                self.assertEqual(owner["state"], "released")
                self.assertEqual(self.option(self.calls[-1][0], "--database"), owner["database"])
                self.assertEqual([(entry["state"], entry["identity"]["database"]) for entry in sealed],
                                 [("sealed", owner["database"])])
                self.assertEqual(self.fixture_database(name)["state"], "removed")
                fallback.assert_not_called()

    def test_owned_drop_deadline_failure(self):
        name = "deadline"
        owner = self.root / name / "ownership.json"
        before, recovered = [], []

        def client(argv, env, capture=True):
            result = self.completed(argv, env, capture)
            if "drop" not in argv:
                return result
            before.append(owner.read_bytes())
            return subprocess.CompletedProcess(argv, 1, "", (
                "validation fixture postgres drop failed (client=repository-go-driver timeout=1m0s): "
                "owned database teardown: context deadline exceeded\nexit status 2\n"))

        def recover(identity, checkout, env=None):
            # Recovery succeeds here, so only the failed drop can fail the run.
            recovered.append((identity["database"], self.fixture_database(name)["state"]))
            return "removed", "dropped by recovery"

        stderr = io.StringIO()
        with patch.object(resources, "drop_database", side_effect=recover), contextlib.redirect_stderr(stderr):
            status, _, phases = self.run_owned_fixture(name, "postgres", client)
        self.assertEqual(status, 2)
        drops = [call for call, _ in self.calls if "drop" in call]
        self.assertEqual([self.option(call, "--timeout") for call in drops], ["60s"])
        self.assertEqual([owner.read_bytes()], before)
        record = json.loads(before[0])
        self.assertEqual(record["state"], "owned")
        self.assertEqual(self.option(drops[0], "--database"), record["database"])
        self.assertEqual(recovered, [(record["database"], "sealed")])
        outcomes = [(p["phase"], p["outcome"]) for p in phases]
        self.assertEqual([p["detail"] for p in phases if (p["phase"], p["outcome"]) == ("gate", "success")],
                         ["exit_status=0"])
        self.assertNotIn(("gate", "failure"), outcomes)
        self.assertNotIn(("teardown", "success"), outcomes)
        self.assertIn(("resource-cleanup", "success"), outcomes)
        # The outer teardown message and the inner drop message both name the
        # limit of the drop. The Go helper then prints the same limit as 1m0s.
        failure = [p["detail"] for p in phases if (p["phase"], p["outcome"]) == ("teardown", "failure")][-1]
        for text in (failure, stderr.getvalue()):
            self.assertIn("context deadline exceeded", text)
            self.assertEqual(re.findall(r"timeout=([^\s)]+)", text), ["60s", "60s", "1m0s"])

    def test_two_preparations_are_unique_and_credentials_are_not_retained(self):
        with patch.object(fixtures, "_run", side_effect=self.completed):
            first, first_env = fixtures.prepare(self.config, self.env, self.root / "first")
            second, second_env = fixtures.prepare(self.config, self.env, self.root / "second")
        self.assertNotEqual(first["database"], second["database"])
        self.assertTrue(first["database"].endswith("_test"))
        self.assertNotEqual(first_env["CONVEYOR_TEST_DATABASE_URL"], second_env["CONVEYOR_TEST_DATABASE_URL"])
        for path in self.root.rglob("*"):
            if path.is_file():
                # The key file holds random bytes, which are not text.
                self.assertNotIn(b"private", path.read_bytes())

    @staticmethod
    def secret_forms(name, value):
        """Return every form in which a record or a log could show the bytes."""
        text = value.decode("latin-1")
        forms = {"raw": value, "hex": value.hex().encode(), "base64": base64.b64encode(value),
                 "json escape": json.dumps(text)[1:-1].encode(), "utf-8": text.encode(),
                 "python escape": repr(value)[2:-1].encode()}
        return {name + " as " + form: data for form, data in forms.items()}

    @staticmethod
    def shown_forms(data, forms):
        """Name the secret forms in the bytes or in a value decoded from them."""
        texts = [data]

        def collect(value):
            if isinstance(value, dict):
                for key, item in value.items():
                    collect(key)
                    collect(item)
            elif isinstance(value, list):
                for item in value:
                    collect(item)
            elif isinstance(value, str):
                texts.append(value.encode("utf-8", "surrogatepass"))

        for document in (data, *data.splitlines()):
            try:
                collect(json.loads(document))
            except ValueError:
                continue
        return sorted(name for name, form in forms.items() if any(form in text for text in texts))

    def test_fixture_url_fingerprint_and_secret_boundaries(self):
        password = "made-up p@ss/word%1"
        encoded = quote(password, safe="")
        self.assertNotEqual(encoded, password)
        env = {"ROOT_URL": f"postgres://user:{encoded}@127.0.0.1:5432/conveyor_test?sslmode=disable"}
        state = self.root / "fingerprint"
        invocation = resources.Invocation.create("fingerprint-task", fixtures.ROOT, ["test"], tmp=False)
        self.addCleanup(lambda: invocation.owner and invocation.finish())

        def client(argv, client_env, capture=True):
            print("client-stdout-marker")
            print("client-stderr-marker", file=sys.stderr)
            return self.completed(argv, client_env, capture)

        stdout, stderr = io.StringIO(), io.StringIO()
        with patch.object(fixtures, "_run", side_effect=client), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            ownership, child_env = fixtures.prepare(self.config, env, state, invocation=invocation)
        self.assertIn("client-stdout-marker", stdout.getvalue())
        self.assertIn("client-stderr-marker", stderr.getvalue())

        database = ownership["database"]
        prepared = child_env["CONVEYOR_TEST_DATABASE_URL"]
        self.assertEqual([self.option(call, "--database") for call, _ in self.calls if "create" in call], [database])
        self.assertTrue(prepared == f"postgres://user:{encoded}@127.0.0.1:5432/{database}?sslmode=disable",
                        "the prepared URL does not name the owned database with the encoded password")

        published = {name: path.read_bytes() for name, path in (
            ("ownership.json", state / "ownership.json"), ("phases.jsonl", state / "phases.jsonl"),
            ("inventory.json", invocation.path / "inventory.json"))}
        for name, data in published.items():
            self.assertTrue(database.encode() in data, name + " does not name the database")
        record = json.loads(published["ownership.json"])
        self.assertEqual((record["database"], record["state"]), (database, "owned"))
        phases = [json.loads(line) for line in published["phases.jsonl"].splitlines()]
        self.assertEqual([(p["phase"], p["outcome"]) for p in phases],
                         [("prepare", "started"), ("prepare", "success")])
        entry, = [e for e in json.loads(published["inventory.json"])["resources"] if e["kind"] == "database"]
        self.assertEqual((entry["state"], entry["identity"]["database"]), ("sealed", database))

        # The failures below name the broken rule and never print a value.
        self.assertFalse("url_sha256" in record, "the ownership record still has the plain hash field")
        self.assertTrue("url_fingerprint" in record, "the ownership record has no keyed fingerprint")
        fingerprint = record["url_fingerprint"]
        self.assertFalse(fingerprint == hashlib.sha256(prepared.encode()).hexdigest(),
                         "the fingerprint is a plain SHA-256 of the prepared URL")
        key_path = state / "url-fingerprint.key"
        key = key_path.read_bytes()
        self.assertTrue(fingerprint == hmac.new(key, prepared.encode(), hashlib.sha256).hexdigest(),
                        "the fingerprint is not the HMAC of the prepared URL under the key file")
        self.assertEqual(stat.S_IMODE(key_path.stat().st_mode), 0o600)
        self.assertEqual(len(key), 32)

        keys = self.secret_forms("key", key)
        passwords = {**self.secret_forms("password", password.encode()),
                     **self.secret_forms("encoded password", encoded.encode())}
        # Each search must find a planted secret before its silence means anything.
        for form, planted in {**keys, **passwords}.items():
            self.assertIn(form, self.shown_forms(b"before " + planted + b" after", {**keys, **passwords}))
        self.assertIn("key as utf-8", self.shown_forms(json.dumps({"k": key.decode("latin-1")}).encode(), keys))
        self.assertIn("encoded password as raw", self.shown_forms(prepared.encode(), passwords))
        published.update({"stdout": stdout.getvalue().encode(), "stderr": stderr.getvalue().encode(),
                          "returned ownership": json.dumps(ownership).encode()})
        for name, data in published.items():
            self.assertEqual(self.shown_forms(data, {**keys, **passwords}), [], name + " shows a secret")
            self.assertNotIn(b"url-fingerprint.key", data, name + " names the key file")
        # The gate needs the prepared URL in its environment, but never the key.
        self.assertEqual(self.shown_forms(json.dumps(child_env).encode(), keys), [], "the child environment shows the key")

        with patch.object(fixtures, "_run", side_effect=self.completed):
            fixtures.teardown(self.config, env, ownership, state, invocation=invocation)
        released = json.loads((state / "ownership.json").read_text())
        self.assertEqual(released["state"], "released")
        self.assertTrue(released["url_fingerprint"] == fingerprint, "teardown changed the fingerprint")
        self.assertTrue(key_path.read_bytes() == key, "teardown changed the key file")

    @contextlib.contextmanager
    def traced_key(self, state, write_limit=None):
        """Record the real calls that store the key, the record and the database."""
        events, draws, descriptors = [], [], set()
        real = {name: getattr(os, name) for name in ("urandom", "open", "write", "close")}
        real_owner = fixtures._write_owner

        def urandom(size):
            draws.append(real["urandom"](size))
            return draws[-1]

        def open_file(path, flags, *args, **kwargs):
            tracked = Path(os.fsdecode(path)) == state / "url-fingerprint.key" if not isinstance(path, int) else False
            if tracked:
                events.append(("open", "exclusive" if flags & os.O_EXCL else "shared"))
            descriptor = real["open"](path, flags, *args, **kwargs)
            if tracked:
                descriptors.add(descriptor)
                events.append(("created", stat.S_IMODE(os.fstat(descriptor).st_mode)))
            return descriptor

        def write(descriptor, data):
            if descriptor not in descriptors:
                return real["write"](descriptor, data)
            mode = stat.S_IMODE(os.fstat(descriptor).st_mode)
            events.append(("write", mode, real["write"](descriptor, data[:write_limit])))
            return events[-1][2]

        def close(descriptor):
            real["close"](descriptor)
            if descriptor in descriptors:
                descriptors.discard(descriptor)
                events.append(("close",))

        def owner(path, ownership, **kwargs):
            events.append(("owner", ownership["state"]))
            return real_owner(path, ownership, **kwargs)

        def client(argv, env, capture=True):
            events.append(("client", self.option(argv, "--action")))
            return self.completed(argv, env, capture)

        with patch.object(os, "urandom", side_effect=urandom), patch.object(os, "open", side_effect=open_file), \
                patch.object(os, "write", side_effect=write), patch.object(os, "close", side_effect=close), \
                patch.object(fixtures, "_write_owner", side_effect=owner), \
                patch.object(fixtures, "_run", side_effect=client):
            yield events, draws

    def test_fixture_url_key_publication_order(self):
        keys = []
        for mask in (0o000, 0o777):
            with self.subTest(umask=oct(mask)):
                state = self.root / ("mask-" + oct(mask))
                state.mkdir(mode=0o700)
                with self.traced_key(state) as (events, draws):
                    previous = os.umask(mask)
                    try:
                        fixtures.prepare(self.config, self.env, state)
                    finally:
                        os.umask(previous)
                kinds = [event[0] for event in events]
                self.assertIn("write", kinds, "no write of the key was observed")
                self.assertIn("owner", kinds, "no ownership write was observed")
                created = [event[1] for event in events if event[0] == "created"]
                self.assertEqual([mode & 0o177 for mode in created], [0], "a new key file is open to other users")
                writes = [event[1:] for event in events if event[0] == "write"]
                self.assertEqual([oct(mode) for mode, _ in writes], [oct(0o600)],
                                 "the key file is not owner-only at its first byte")
                key_path = state / "url-fingerprint.key"
                self.assertEqual(oct(stat.S_IMODE(key_path.stat().st_mode)), oct(0o600))
                key = key_path.read_bytes()
                self.assertEqual([len(draw) for draw in draws], [32], "the preparation did not draw 32 random bytes once")
                self.assertTrue(draws == [key], "the key file does not hold the drawn bytes")
                self.assertEqual([size for _, size in writes], [32])
                self.assertLess(kinds.index("close"), kinds.index("owner"),
                                "the ownership record precedes the closed key file")
                self.assertEqual(kinds, ["open", "created", "write", "close", "owner", "client", "owner"])
                keys.append(key)
        self.assertEqual(len(keys), 2)
        self.assertTrue(keys[0] != keys[1], "two preparations share one key")

    def test_fixture_url_key_failure_stops_prepare(self):
        sentinel = b"an older key that stays"
        for case in ("control", "collision", "partial write"):
            with self.subTest(case=case):
                self.calls = []
                state = self.root / case.replace(" ", "-")
                state.mkdir(mode=0o700)
                key_path = state / "url-fingerprint.key"
                if case == "collision":
                    key_path.write_bytes(sentinel)
                    key_path.chmod(0o640)
                invocation = resources.Invocation.create(state.name, fixtures.ROOT, ["test"], tmp=False)
                self.addCleanup(lambda invocation=invocation: invocation.owner and invocation.finish())
                register = invocation.register
                with self.traced_key(state, write_limit=5 if case == "partial write" else None) as (events, _):
                    def observed(*args, **kwargs):
                        events.append(("register",))
                        return register(*args, **kwargs)

                    with patch.object(invocation, "register", side_effect=observed):
                        if case == "control":
                            fixtures.prepare(self.config, self.env, state, invocation=invocation)
                        else:
                            with self.assertRaisesRegex(fixtures.FixtureError, "preparation failed.*fixture URL key"):
                                fixtures.prepare(self.config, self.env, state, invocation=invocation)
                kinds = [event[0] for event in events]
                phases = [json.loads(line) for line in (state / "phases.jsonl").read_text().splitlines()]
                outcomes = [(p["phase"], p["outcome"]) for p in phases]
                databases = [entry for entry in resources.load_inventory(invocation.path)["resources"]
                             if entry["kind"] == "database"]
                self.assertEqual(events[0], ("open", "exclusive"))
                if case == "control":
                    self.assertEqual(kinds, ["open", "created", "write", "close", "register",
                                             "owner", "client", "owner", "client"])
                    self.assertEqual(outcomes, [("prepare", "started"), ("prepare", "success")])
                    self.assertTrue((state / "ownership.json").exists())
                    self.assertEqual([entry["state"] for entry in databases], ["sealed"])
                    continue
                if case == "collision":
                    self.assertEqual(kinds, ["open"])
                    self.assertTrue(key_path.read_bytes() == sentinel, "the older key file changed")
                    self.assertEqual(stat.S_IMODE(key_path.stat().st_mode), 0o640)
                else:
                    self.assertEqual(events[2], ("write", 0o600, 5))
                    self.assertEqual(kinds, ["open", "created", "write", "close"])
                    self.assertEqual(len(key_path.read_bytes()), 5)
                    self.assertEqual(stat.S_IMODE(key_path.stat().st_mode), 0o600)
                self.assertEqual(outcomes, [("prepare", "started"), ("prepare", "failure")])
                self.assertNotIn(key_path.name, phases[-1]["detail"])
                self.assertFalse((state / "ownership.json").exists(), "a record was written without a complete key")
                self.assertEqual(databases, [])
                self.assertEqual(self.calls, [])

    def test_fixture_legacy_owner_needs_no_url_key(self):
        for name, extra in (("plain-hash", {"url_sha256": "0" * 64}), ("no-field", {})):
            with self.subTest(record=name):
                self.calls = []
                state = self.root / name
                state.mkdir(mode=0o700)
                database = "conveyor_" + name.replace("-", "_") + "_test"
                ownership = {
                    "schema": 1, "backend": "postgres", "database": database, "token": "0123456789ab",
                    "endpoint": "127.0.0.1:5432", "url_env": "ROOT_URL",
                    "prepared_url_env": "CONVEYOR_TEST_DATABASE_URL", "external_network": None,
                    "free_bytes_at_prepare": 1, "created_at": 1.0, "state": "owned", **extra,
                }
                owner = state / "ownership.json"
                owner.write_text(json.dumps(ownership))
                with patch.object(fixtures, "_run", side_effect=self.completed):
                    fixtures.teardown(self.config, self.env, ownership, state)
                self.assertEqual([(self.option(call, "--action"), self.option(call, "--database"))
                                  for call, _ in self.calls], [("drop", database)])
                released = json.loads(owner.read_text())
                self.assertGreater(released.pop("released_at"), 1.0)
                self.assertEqual(released, dict(ownership, state="released"))
                self.assertFalse((state / "url-fingerprint.key").exists())

    def test_missing_configuration_and_capacity_are_distinct(self):
        with self.assertRaisesRegex(fixtures.FixtureError, "required configuration.*unset"):
            fixtures.prepare(self.config, {}, self.root / "missing")
        self.config["minimum_free_bytes"] = 10**30
        with self.assertRaisesRegex(fixtures.FixtureError, "capacity probe failed"):
            fixtures.prepare(self.config, self.env, self.root / "capacity")
        missing = (self.root / "missing" / "phases.jsonl").read_text()
        self.assertIn("configuration-failure", missing)

    def test_singlestore_default_requires_usable_creation_headroom(self):
        self.config.update(
            backend="singlestore", url_env="SS_URL",
            prepared_url_env="CONVEYOR_TEST_SINGLESTORE_URL", minimum_free_bytes=0,
        )
        safe = {"SS_URL": "root:private@tcp(127.0.0.1:3306)/conveyor_test"}
        usage = shutil.disk_usage(self.root)
        simulated = usage.__class__(usage.total, usage.used, fixtures.SINGLESTORE_MINIMUM_BYTES - 1)
        with patch.object(fixtures.shutil, "disk_usage", return_value=simulated):
            with self.assertRaisesRegex(fixtures.FixtureError, "capacity probe failed"):
                fixtures.prepare(self.config, safe, self.root / "headroom")

    def test_external_network_is_inspected_but_never_pruned(self):
        self.env["EXTERNAL_NETWORK"] = "shared-ci"

        def unavailable(argv, env, capture=True):
            self.calls.append((list(argv), dict(env)))
            return subprocess.CompletedProcess(argv, 1, "", "network absent")

        with patch.object(fixtures, "_run", side_effect=unavailable):
            with self.assertRaisesRegex(fixtures.FixtureError, "will not create, prune, or delete"):
                fixtures.prepare(self.config, self.env, self.root / "network")
        flattened = " ".join(" ".join(call) for call, _ in self.calls)
        self.assertIn("docker network inspect shared-ci", flattened)
        for forbidden in ("prune", " rm", "delete"):
            self.assertNotIn(forbidden, flattened)

    def test_singlestore_requires_test_parent_and_uses_repository_driver(self):
        self.config.update(backend="singlestore", url_env="SS_URL", prepared_url_env="CONVEYOR_TEST_SINGLESTORE_URL")
        unsafe = {"SS_URL": "root:private@tcp(127.0.0.1:3306)/production"}
        with self.assertRaisesRegex(fixtures.FixtureError, "must end in _test"):
            fixtures.prepare(self.config, unsafe, self.root / "unsafe")
        safe = {"SS_URL": "root:private@tcp(127.0.0.1:3306)/conveyor_test"}
        with patch.object(fixtures, "_run", side_effect=self.completed):
            ownership, _ = fixtures.prepare(self.config, safe, self.root / "safe")
        self.assertEqual(ownership["backend"], "singlestore")
        self.assertTrue(any(call[:3] == ["go", "run", fixtures.HELPER] for call, _ in self.calls))
        self.assertFalse(any(call and Path(call[0]).name == "mysql" for call, _ in self.calls))

    def test_teardown_refuses_changed_ownership_and_drops_only_owned_name(self):
        with patch.object(fixtures, "_run", side_effect=self.completed):
            ownership, _ = fixtures.prepare(self.config, self.env, self.root / "owned")
            owner = self.root / "owned" / "ownership.json"
            recorded = owner.read_bytes()
            # The first name passes the name check, so only the comparison with
            # the ownership record can refuse it.
            for name in ("conveyor_another_owner_test", "production"):
                with self.subTest(database=name):
                    altered = dict(ownership, database=name)
                    with self.assertRaisesRegex(fixtures.FixtureError, "ownership identity changed"):
                        fixtures.teardown(self.config, self.env, altered, self.root / "owned")
                    self.assertEqual([call for call, _ in self.calls if "drop" in call], [])
                    self.assertEqual(owner.read_bytes(), recorded)
            fixtures.teardown(self.config, self.env, ownership, self.root / "owned")
        drop = [call for call, _ in self.calls if "drop" in call]
        self.assertEqual(len(drop), 1)
        self.assertEqual(self.option(drop[0], "--database"), ownership["database"])
        released = json.loads(owner.read_text())
        self.assertEqual(released.pop("state"), "released")
        self.assertGreater(released.pop("released_at"), 0)
        self.assertEqual(released, {key: value for key, value in ownership.items() if key != "state"})

    def test_diagnostic_redacts_driver_credentials_but_keeps_operation(self):
        error = fixtures._diagnostic(
            "postgres", "database creation", "127.0.0.1:5432",
            "dial postgres://user:private@127.0.0.1/db failed",
        )
        self.assertNotIn("private", str(error))
        self.assertIn("database creation", str(error))
        self.assertIn("127.0.0.1:5432", str(error))

    def test_diagnostic_ignores_go_run_exit_trailer(self):
        error = fixtures._diagnostic(
            "singlestore", "database creation", "127.0.0.1:3306",
            "validation fixture singlestore create failed: not enough disk\nexit status 2\n",
        )
        self.assertIn("not enough disk", str(error))
        self.assertNotIn("exit status", str(error))

    def test_diagnostic_redacts_driver_username(self):
        error = fixtures._diagnostic(
            "postgres", "database creation", "127.0.0.1:5432",
            "failed to connect to `user=fixture-admin database=postgres`: connection refused",
        )
        self.assertNotIn("fixture-admin", str(error))
        self.assertIn("user=[redacted]", str(error))

    def lifecycle_doubles(self, order, child_env=None):
        ownership = {"backend": "postgres", "database": "conveyor_a1_test",
                     "prepared_url_env": "CONVEYOR_TEST_DATABASE_URL", "url_env": "ROOT_URL"}
        child_env = child_env or dict(os.environ, CONVEYOR_TEST_DATABASE_URL=self.env["ROOT_URL"])
        return (
            patch.object(fixtures, "prepare", side_effect=lambda *a, **k: (order.append("prepare") or (ownership, dict(child_env)))),
            patch.object(fixtures, "probe", side_effect=lambda c, e, o, s, label: order.append(label) or {}),
            patch.object(fixtures, "teardown", side_effect=lambda *a, **k: order.append("teardown")),
        )

    def test_lifecycle_orders_snapshots_around_gate_and_teardown_on_failure(self):
        order = []
        marker = self.root / "gate-ran"
        prepare, probe, teardown = self.lifecycle_doubles(order)
        with prepare, probe, teardown:
            status = fixtures.run_lifecycle(self.config, self.root / "run",
                                            ["sh", "-c", f"touch {marker}; exit 7"])
        self.assertEqual(status, 7)
        self.assertTrue(marker.exists())
        self.assertEqual(order, ["prepare", "before-snapshot", "after-snapshot", "teardown"])
        phases = [json.loads(line) for line in (self.root / "run" / "phases.jsonl").read_text().splitlines()]
        self.assertIn(("gate", "failure"), [(p["phase"], p["outcome"]) for p in phases])
        self.assertIn(("resource-cleanup", "success"), [(p["phase"], p["outcome"]) for p in phases])
        inventories = list((self.root / "state" / "conveyor" / "manual-validation" / "invocations").iterdir())
        self.assertEqual(len(inventories), 1)
        inventory = resources.load_inventory(inventories[0])
        self.assertEqual(inventory["state"], "completed")
        self.assertTrue(all(entry["state"] in ("removed", "absent") for entry in inventory["resources"]))

    def test_gate_timeout_and_signal_stop_descendants_that_outlive_the_gate(self):
        for mode in ("timeout", "sigterm"):
            with self.subTest(mode=mode):
                order = []
                pid_file = self.root / (mode + ".pid")
                command = ["python3", "-c", "import subprocess, sys, time; "
                           "p = subprocess.Popen(['sleep', '30']); open(sys.argv[1], 'w').write(str(p.pid)); "
                           "time.sleep(30)", str(pid_file)]
                prepare, probe, teardown = self.lifecycle_doubles(order)
                timer = None
                if mode == "sigterm":
                    def interrupt():
                        deadline = time.time() + 5
                        while not pid_file.exists() and time.time() < deadline:
                            time.sleep(0.02)
                        os.kill(os.getpid(), signal.SIGTERM)
                    timer = threading.Thread(target=interrupt)
                    timer.start()
                with prepare, probe, teardown:
                    status = fixtures.run_lifecycle(self.config, self.root / mode, command,
                                                    gate_timeout=1.5 if mode == "timeout" else 0)
                if timer is not None:
                    timer.join()
                self.assertEqual(status, 124 if mode == "timeout" else 128 + signal.SIGTERM)
                self.assertFalse(_alive(int(pid_file.read_text())), "descendant survived the gate")
                self.assertEqual(order[-2:], ["after-snapshot", "teardown"])
                phases = [json.loads(line) for line in (self.root / mode / "phases.jsonl").read_text().splitlines()]
                gate = [p["outcome"] for p in phases if p["phase"] == "gate"]
                self.assertEqual(gate[-1], "timeout" if mode == "timeout" else "interrupted")

    def test_managed_postgres_feeds_owned_container_into_fixture_preparation(self):
        seen = {}

        def managed(invocation, checkout, env, external_network=None):
            return {"url": "postgres://conveyor:conveyor@127.0.0.1:20001/conveyor_test?sslmode=disable",
                    "port": 20001, "project": "conveyor-test-" + invocation.id, "container": "c" * 64,
                    "budget": {"memory": "2g", "tmpfs": "1g"}}

        def prepare(config, base_env, state, invocation=None, server=None):
            seen.update(url=base_env[config["url_env"]], server=server, invocation=invocation)
            raise fixtures.FixtureError("stop after preparation")

        with patch.object(resources, "start_managed_postgres", side_effect=managed), \
                patch.object(fixtures, "prepare", side_effect=prepare):
            status = fixtures.run_lifecycle(self.config, self.root / "managed", ["true"], managed_postgres=True)
        self.assertEqual(status, 2)
        self.assertIn("127.0.0.1:20001", seen["url"])
        self.assertEqual(seen["server"], {"server": "invocation-container", "container": "c" * 64})
        phases = (self.root / "managed" / "phases.jsonl").read_text()
        self.assertIn('"managed-container"', phases)
        self.assertIn('"not-run"', phases)

    def test_owned_database_is_registered_sealed_and_released_in_the_inventory(self):
        invocation = resources.Invocation.create("fixture-task", fixtures.ROOT, ["test"], tmp=False)
        self.addCleanup(lambda: invocation.owner and invocation.finish())
        with patch.object(fixtures, "_run", side_effect=self.completed):
            ownership, _ = fixtures.prepare(self.config, self.env, self.root / "inventory", invocation=invocation)
            entry = invocation.resource(ownership["resource"])
            self.assertEqual(entry["state"], "sealed")
            self.assertEqual(entry["identity"]["incarnation"], "16384")
            self.assertEqual(entry["identity"]["server"], "external")
            self.assertNotIn("private", json.dumps(invocation.inventory))
            fixtures.teardown(self.config, self.env, ownership, self.root / "inventory", invocation=invocation)
        self.assertEqual(invocation.resource(ownership["resource"])["state"], "removed")

    def test_postgres_production_parent_is_refused_before_any_client_or_capacity_probe(self):
        for database in ("production", "postgres", "", "production?dbname=conveyor_test"):
            with self.subTest(database=database), \
                 patch.object(fixtures, "_run") as client, \
                 patch.object(fixtures, "_check_capacity") as capacity:
                unsafe = {"ROOT_URL": "postgres://admin:private@foreign.example:5432/" + database}
                with self.assertRaisesRegex(fixtures.FixtureError, "must end in _test"):
                    fixtures.prepare(self.config, unsafe, self.root / ("unsafe-" + str(len(database))))
                client.assert_not_called()
                capacity.assert_not_called()

    def test_before_probe_failure_retains_after_snapshot_before_owned_teardown(self):
        state = self.root / "before-failure"
        original = self.completed
        probes = 0

        def client(argv, env, capture=True):
            nonlocal probes
            if "probe" in argv:
                probes += 1
                if probes == 1:
                    return subprocess.CompletedProcess(argv, 2, "", "connection refused")
            return original(argv, env, capture)

        with patch.dict(os.environ, self.env), \
             patch.object(fixtures, "_run", side_effect=client), \
             patch.object(resources, "start_process") as gate:
            self.assertEqual(fixtures.run_lifecycle(self.config, state, ["make", "gate"]), 2)
            gate.assert_not_called()
        phases = [json.loads(line) for line in (state / "phases.jsonl").read_text().splitlines()]
        self.assertEqual([(p["phase"], p["outcome"]) for p in phases if p["outcome"] in
                          ("started", "not-run")], [
            ("prepare", "started"), ("before-snapshot", "started"), ("gate", "not-run"),
            ("after-snapshot", "started"), ("teardown", "started"),
        ])
        self.assertEqual(json.loads((state / "ownership.json").read_text())["state"], "released")
        self.assertTrue(json.loads((state / "after-snapshot.json").read_text())["instance"].endswith("_test"))
        self.assertNotIn("private", (state / "phases.jsonl").read_text())

    def test_preparation_failures_include_client_timeout_and_safe_actionable_detail(self):
        for kind in ("client", "network", "capacity"):
            with self.subTest(kind=kind):
                if kind == "client":
                    failure = patch.object(fixtures, "_run", side_effect=FileNotFoundError("go executable unavailable"))
                elif kind == "network":
                    failure = patch.object(fixtures, "_run", return_value=subprocess.CompletedProcess([], 2, "", "connection refused"))
                else:
                    failure = patch.object(fixtures, "_check_capacity", side_effect=fixtures.FixtureError("capacity probe failed: 1 bytes free, 20 required"))
                with failure, self.assertRaises(fixtures.FixtureError) as caught:
                    fixtures.prepare(self.config, self.env, self.root / kind)
                diagnostic = str(caught.exception)
                self.assertIn("client=repository-go-driver", diagnostic)
                self.assertIn("tool=go-run", diagnostic)
                self.assertIn("timeout=1s", diagnostic)
                self.assertNotIn("private", diagnostic)
                self.assertIn({"client": "go executable unavailable", "network": "connection refused",
                               "capacity": "1 bytes free, 20 required"}[kind], diagnostic)

    def test_run_action_parses_options_before_reaching_fixture_preparation(self):
        lifecycle = Mock(return_value=7)
        state = self.root / "direct-make-entrypoint"
        with patch.object(fixtures, "run_lifecycle", lifecycle):
            status = fixtures.main([
                "run", "--backend", "postgres", "--url-env", "ROOT_URL",
                "--prepared-url-env", "CONVEYOR_TEST_DATABASE_URL",
                "--state", str(state), "--", "make", "_test-integration-postgres",
            ])
        self.assertEqual(status, 7)
        config, parsed_state, command = lifecycle.call_args.args
        self.assertEqual(config["backend"], "postgres")
        self.assertEqual(parsed_state, state.resolve())
        self.assertEqual(command, ["make", "_test-integration-postgres"])
        self.assertFalse(lifecycle.call_args.kwargs["managed_postgres"])

    def test_postgres_target_owns_its_container_through_one_managed_invocation(self):
        makefile = (fixtures.ROOT / "Makefile").read_text()
        target = makefile.split("test-integration: compose-check test-validation-docker\n", 1)[1].split(
            "test-integration-ci:", 1
        )[0]
        prepared, standalone = target.split("else", 1)
        self.assertIn("_test-integration-postgres", prepared)
        self.assertNotIn("validation_fixtures.py", prepared)
        self.assertIn("--managed-postgres", standalone)
        self.assertIn("CONVEYOR_FIXTURE_STATE", standalone)
        for retired in ("test-db-up", "test-db-down", "trap", "docker compose"):
            self.assertNotIn(retired, target)

    def test_database_targets_mutate_only_a_named_invocation(self):
        makefile = (fixtures.ROOT / "Makefile").read_text()
        down = makefile.split("test-db-down:", 1)[1].split("\n\n", 1)[0]
        self.assertIn('validation_resources.py recover --invocation "$(INVOCATION)"', down)
        self.assertIn("INVOCATION=", down)
        for forbidden in ("docker compose", "--remove-orphans", "prune"):
            self.assertNotIn(forbidden, down)
        up = makefile.split("test-db-up:", 1)[1].split("\n\n", 1)[0]
        self.assertIn("validation_fixtures.py up", up)

    def test_identity_reports_pins_and_recorded_containers(self):
        self.assertTrue(fixtures.database_identity(None, {}).startswith("auto\tconveyor-test-<invocation-id>"))
        self.assertTrue(fixtures.database_identity(None, {"TEST_POSTGRES_PORT": "25432"}).startswith("25432\t"))
        invocation = resources.Invocation.create("fixture-task", fixtures.ROOT, ["test"], tmp=False)
        rid = invocation.register("container", {"project": "conveyor-test-x", "port": 25433}, role="postgres")
        invocation.seal(rid, {"id": "f" * 64})
        invocation.finish(detached=True)
        self.assertEqual(fixtures.database_identity(str(invocation.path), {}),
                         "25433\tconveyor-test-x\t" + "f" * 64)


def dockerfile_instructions(text):
    """Return (keyword, arguments) for each logical Dockerfile instruction.

    Comment lines are dropped even inside a continuation, as the Docker parser
    does, so a comment never counts as an instruction or hides one.
    """
    instructions, pending = [], []

    def finish():
        # Docker separates the keyword from its arguments with any whitespace,
        # so a tab must split them as a space does.
        keyword, *rest = re.split(r"\s+", " ".join(pending), maxsplit=1)
        instructions.append((keyword.upper(), rest[0].strip() if rest else ""))

    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.endswith("\\"):
            pending.append(line[:-1].strip())
            continue
        pending.append(line)
        finish()
        pending = []
    if pending:
        finish()
    return instructions


_DOCKER_VARIABLE = re.compile(r"\$(?:\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}|([A-Za-z_][A-Za-z0-9_]*))")
_PINNED_IMAGE = re.compile(r"@sha256:[0-9a-f]{64}$")
# A GitHub CLI binary, archive, or package file: gh, gh_2.60.0_linux_amd64.tar.gz, gh.deb.
_GH_FILE = re.compile(r"^gh(?:_[0-9A-Za-z._-]+|\.(?:tar\.gz|tgz|zip|deb|rpm|apk))?$")
_TOKEN_SPLIT = re.compile(r"[\s;&|()<>`'\"=,\[\]]+")


def _dockerfile_tokens(arguments):
    return [token for token in _TOKEN_SPLIT.split(arguments) if token]


def _names_github_cli(token):
    path = token.split("?", 1)[0].rstrip("/")
    # A package name can carry an architecture qualifier, as in gh:amd64.
    name = path.rsplit("/", 1)[-1].split(":", 1)[0]
    return bool(_GH_FILE.match(name))


def dockerfile_problems(text):
    """List the reasons a Dockerfile breaks the image hardening rules."""
    problems = []
    global_args, stages, final_user, final_stage = {}, set(), None, None
    seen_from = False
    for keyword, arguments in dockerfile_instructions(text):
        if keyword == "ARG" and not seen_from:
            name, _, default = arguments.partition("=")
            global_args[name.strip()] = default.strip().strip('"')
        elif keyword == "FROM":
            seen_from = True
            words = [word for word in arguments.split() if not word.startswith("--")]
            if not words:
                problems.append("FROM names no image")
                continue
            reference, alias = words[0], None
            if len(words) >= 3 and words[1].upper() == "AS":
                alias = words[2].lower()

            def resolve(match):
                name = match.group(1) or match.group(3)
                if name in global_args and global_args[name]:
                    return global_args[name]
                if match.group(2) is not None:
                    return match.group(2)
                problems.append(f"FROM {reference}: {name} has no default")
                return ""

            image = _DOCKER_VARIABLE.sub(resolve, reference)
            if image and image.lower() not in stages and image != "scratch" and not _PINNED_IMAGE.search(image):
                problems.append(f"FROM {reference} resolves to {image!r} without a sha256 digest")
            if alias:
                stages.add(alias)
            final_stage, final_user = alias or image, None
        elif keyword == "USER":
            final_user = arguments.split()[0] if arguments else ""
        if keyword in ("RUN", "COPY", "ADD"):
            for token in _dockerfile_tokens(arguments):
                if _names_github_cli(token):
                    problems.append(f"{keyword} brings the GitHub CLI into the image through {token!r}")
    if final_stage is None:
        problems.append("Dockerfile has no FROM")
    elif final_user is None:
        problems.append("runtime stage sets no USER, so it runs as root")
    elif final_user.split(":", 1)[0] in ("", "root", "0"):
        problems.append(f"runtime stage runs as {final_user!r}")
    return problems


class DockerfileHardeningTests(unittest.TestCase):
    """The release image uses pinned bases, runs unprivileged, and ships no GitHub CLI."""

    def setUp(self):
        self.text = (fixtures.ROOT / "Dockerfile").read_text()

    def mutate(self, old, new):
        self.assertIn(old, self.text)
        return self.text.replace(old, new, 1)

    def test_repository_dockerfile_is_hardened(self):
        self.assertEqual(dockerfile_problems(self.text), [])
        froms = [arguments for keyword, arguments in dockerfile_instructions(self.text) if keyword == "FROM"]
        self.assertEqual(len(froms), 2, "positive control: both stages were parsed")
        self.assertIn("--platform", froms[0])

    def test_parser_ignores_comments_and_joins_continuations(self):
        text = "FROM scratch\nRUN echo one \\\n# gh is mentioned only in a comment\n    two\nUSER\t10001\n"
        self.assertEqual(dockerfile_instructions(text), [("FROM", "scratch"), ("RUN", "echo one two"), ("USER", "10001")])
        self.assertEqual(dockerfile_problems(text), [])

    def test_unsafe_variants_are_rejected(self):
        runtime = "debian:bookworm-slim@sha256:88200866dfff7ea7f5cbcb6ec7c8a701889efe6fe859fe64d6990e4b07ea4171"
        cases = [
            ("unpinned runtime default", "ARG RUNTIME_IMAGE=" + runtime, "ARG RUNTIME_IMAGE=debian:bookworm-slim", "without a sha256 digest"),
            ("truncated digest", "ARG RUNTIME_IMAGE=" + runtime, "ARG RUNTIME_IMAGE=" + runtime[:-1], "without a sha256 digest"),
            ("unpinned platform build base", "FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build",
             "FROM --platform=$BUILDPLATFORM golang:1.24.0-bookworm AS build", "without a sha256 digest"),
            ("literal unpinned runtime", "FROM ${RUNTIME_IMAGE}", "FROM debian:bookworm-slim", "without a sha256 digest"),
            ("undefined image variable", "FROM ${RUNTIME_IMAGE}", "FROM ${MISSING_IMAGE}", "has no default"),
            ("missing USER", "USER 10001:10001\n", "", "sets no USER"),
            ("USER overridden to root", "ENTRYPOINT [", "USER root\nENTRYPOINT [", "runs as 'root'"),
            ("USER overridden to uid 0", "ENTRYPOINT [", "USER 0:0\nENTRYPOINT [", "runs as '0:0'"),
            ("gh package", "ca-certificates git \\", "ca-certificates git gh \\", "GitHub CLI"),
            ("pinned gh package", "ca-certificates git \\", "ca-certificates git gh=2.60.0 \\", "GitHub CLI"),
            ("gh package with architecture", "ca-certificates git \\", "ca-certificates git gh:amd64 \\", "GitHub CLI"),
            ("tab-separated root USER", "ENTRYPOINT [", "USER\troot\nENTRYPOINT [", "runs as 'root'"),
            ("tab-separated gh install", "COPY --from=build /out/conveyor ",
             "RUN\tapt-get install -y gh\nCOPY --from=build /out/conveyor ", "GitHub CLI"),
            ("gh release download", "COPY --from=build /out/conveyor ",
             "RUN curl -fsSL https://github.com/cli/cli/releases/download/v2.60.0/gh_2.60.0_linux_amd64.tar.gz | tar -xz\n"
             "COPY --from=build /out/conveyor ", "GitHub CLI"),
            ("copied gh binary", "COPY --from=build /out/conveyor ",
             "COPY --from=build /usr/bin/gh /usr/local/bin/gh\nCOPY --from=build /out/conveyor ", "GitHub CLI"),
            ("added gh archive", "COPY --from=build /out/conveyor ",
             "ADD https://example.com/gh.tar.gz /opt/\nCOPY --from=build /out/conveyor ", "GitHub CLI"),
        ]
        for label, old, new, reason in cases:
            with self.subTest(label):
                problems = dockerfile_problems(self.mutate(old, new))
                self.assertTrue(any(reason in problem for problem in problems), problems)

    def test_safe_variants_are_accepted(self):
        cases = [
            ("GitHub URL label", "ARG VERSION=dev\nLABEL",
             'ARG VERSION=dev\nLABEL org.opencontainers.image.source="https://github.com/kidus-tiliksew/conveyor"\nLABEL'),
            ("internal stage reference", "FROM ${RUNTIME_IMAGE}", "FROM build AS tools\nRUN true\n\nFROM ${RUNTIME_IMAGE}"),
            ("named non-root user", "USER 10001:10001", "USER conveyor"),
            ("commented gh install", "ENTRYPOINT [", "# RUN apt-get install gh\nENTRYPOINT ["),
        ]
        for label, old, new in cases:
            with self.subTest(label):
                self.assertEqual(dockerfile_problems(self.mutate(old, new)), [])


class ComposeLoopbackBindingTests(unittest.TestCase):
    """Every published test database port binds a loopback address."""

    INVOCATION = "20261001t000000z-aaaaaaaaaaaa"
    PORT = "20001"

    def config(self, ports):
        project = "conveyor-test-" + self.INVOCATION
        labels = {resources.LABEL_INVOCATION: self.INVOCATION}
        return {
            "name": project,
            "services": {"postgres-test": {
                "labels": labels,
                "mem_limit": str(resources.parse_size(resources.DEFAULT_POSTGRES_MEMORY, "memory")),
                "tmpfs": ["/var/lib/postgresql/data:size=" + resources.DEFAULT_POSTGRES_TMPFS],
                "ports": ports,
            }},
            "networks": {"default": {"name": project + "_default", "labels": labels}},
        }

    def check(self, ports):
        """Run the topology check and return (passed, message)."""
        stderr = io.StringIO()
        try:
            with contextlib.redirect_stderr(stderr):
                compose_isolation.check_test_topology(self.config(ports), "synthetic", self.INVOCATION, self.PORT,
                                                      resources.DEFAULT_POSTGRES_MEMORY, resources.DEFAULT_POSTGRES_TMPFS)
        except SystemExit:
            return False, stderr.getvalue()
        return True, stderr.getvalue()

    def mapping(self, **fields):
        entry = {"mode": "ingress", "target": 5432, "published": self.PORT, "protocol": "tcp"}
        entry.update(fields)
        return {key: value for key, value in entry.items() if value is not None}

    def test_loopback_bindings_pass(self):
        for host in ("127.0.0.1", "127.0.0.2", "::1", "[::1]"):
            with self.subTest(host):
                self.assertEqual(self.check([self.mapping(host_ip=host)]), (True, ""))

    def test_unsafe_bindings_fail(self):
        cases = [
            ("wrong port", [self.mapping(host_ip="127.0.0.1", published="5433")], "was not rendered"),
            ("absent host", [self.mapping()], "has no host address"),
            ("empty host", [self.mapping(host_ip="")], "has no host address"),
            ("malformed host", [self.mapping(host_ip="localhost")], "is not an IP address"),
            ("unclosed IPv6 bracket", [self.mapping(host_ip="[::1")], "is not an IP address"),
            ("unopened IPv6 bracket", [self.mapping(host_ip="::1]")], "is not an IP address"),
            ("doubled IPv6 brackets", [self.mapping(host_ip="[[::1]]")], "is not an IP address"),
            ("IPv4 wildcard", [self.mapping(host_ip="0.0.0.0")], "not a loopback address"),
            ("IPv6 wildcard", [self.mapping(host_ip="::")], "not a loopback address"),
            ("external host", [self.mapping(host_ip="192.0.2.10")], "not a loopback address"),
            ("extra unsafe mapping", [self.mapping(host_ip="127.0.0.1"), self.mapping(host_ip="0.0.0.0", published="20099")],
             "published port '20099'"),
        ]
        for label, ports, reason in cases:
            with self.subTest(label):
                passed, message = self.check(ports)
                self.assertFalse(passed, f"accepted {ports}")
                self.assertIn(reason, message)


if __name__ == "__main__":
    unittest.main()
