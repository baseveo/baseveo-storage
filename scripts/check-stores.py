"""Large files and restores through the gateway, on a bucket and on the local disk.

Runs the real storage and gateway, built from the sources, on a disposable Postgres and a
disposable Versity S3 Gateway. Needs Docker, Go, and curl 7.75 or later to sign S3 requests.
"""
import argparse
import concurrent.futures
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import subprocess
import tempfile
import threading
import time

MIB = 1 << 20
BUCKET = "baseveo-check"
MARK = "baseveo-database"
S3_KEY, S3_SECRET = "check-key", secrets.token_hex(16)
DATABASE_PASSWORD = secrets.token_hex(16)
POSTGRES_IMAGE = "postgres:18"
S3_IMAGE = "versity/versitygw:v1.12.0@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158"
# The gateway used to give up after 3 minutes: the slow upload must take longer.
OLD_GATEWAY_LIMIT = 180
SLOW_RATE, SLOW_SIZE = 400_000, 84_000_000

PUBLIC_KEY_PROGRAM = """package main

import (
	"crypto/rand"
	"fmt"

	"github.com/baseveo/baseveo-go/accesstoken"
)

func main() {
	key, err := accesstoken.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	fmt.Println(key.Public().Encode())
}
"""


def run(*command, **options):
    result = subprocess.run([str(part) for part in command], capture_output=True, timeout=600, **options)
    if result.returncode:
        raise RuntimeError(f"failed: {command[0]} {command[1]}\n{(result.stdout + result.stderr).decode()}")
    return result.stdout.decode()


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def wait(condition, what, seconds=60):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if result := condition():
            return result
        time.sleep(0.2)
    raise AssertionError(f"not after {seconds} s: {what}")


def free_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


class Link:
    """The network to the S3 server, whose upload speed can be limited."""

    def __init__(self, target):
        self.target, self.rate = target, None
        self.listener = socket.socket()
        # Small buffers: otherwise a whole part waits in them, and storage counts its answer as late.
        self.listener.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 65536)
        self.listener.bind(("127.0.0.1", 0))
        self.listener.listen()
        self.port = self.listener.getsockname()[1]
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            client, _ = self.listener.accept()
            server = socket.create_connection(("127.0.0.1", self.target))
            threading.Thread(target=self.copy, args=(client, server, True), daemon=True).start()
            threading.Thread(target=self.copy, args=(server, client, False), daemon=True).start()

    def copy(self, source, destination, limited):
        try:
            while data := source.recv(16384):
                destination.sendall(data)
                if limited and self.rate:
                    time.sleep(len(data) / self.rate)
        except OSError:
            pass
        finally:
            for end in (source, destination):
                try:
                    end.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass


class Machine:
    """The programs and the servers that every scenario shares."""

    def __init__(self, folder, storage, gateway):
        self.folder = folder
        for name, source in (("storage", storage), ("gateway", gateway)):
            run("go", "build", "-o", folder / name, f"./cmd/{name}", cwd=source)
        # The gateway wants the key of access tokens, which no request here uses.
        (folder / "key.go").write_text(PUBLIC_KEY_PROGRAM)
        self.public_key = run("go", "run", folder / "key.go", cwd=gateway).strip()
        identifier = secrets.token_hex(4)
        self.postgres, self.s3 = f"check-stores-db-{identifier}", f"check-stores-s3-{identifier}"

    def start(self):
        run("docker", "run", "-d", "--rm", "--name", self.postgres, "-e", f"POSTGRES_PASSWORD={DATABASE_PASSWORD}",
            "-p", "127.0.0.1::5432", POSTGRES_IMAGE)
        run("docker", "run", "-d", "--rm", "--name", self.s3, "-e", f"ROOT_ACCESS_KEY={S3_KEY}",
            "-e", f"ROOT_SECRET_KEY={S3_SECRET}", "-p", "127.0.0.1::7070", "--tmpfs", "/data", S3_IMAGE, "posix", "/data")
        self.postgres_port, self.s3_port = self.port(self.postgres, 5432), self.port(self.s3, 7070)
        # Over TCP, which Postgres only opens once its initialisation is over.
        wait(lambda: subprocess.run(["docker", "exec", self.postgres, "pg_isready", "-h", "127.0.0.1", "-U", "postgres"],
                                    capture_output=True).returncode == 0, "Postgres is ready")
        self.sql("CREATE ROLE anon NOLOGIN; CREATE ROLE authenticated NOLOGIN; CREATE ROLE service_role NOLOGIN BYPASSRLS;"
                 f"CREATE ROLE check_login LOGIN NOINHERIT PASSWORD '{DATABASE_PASSWORD}';"
                 "GRANT anon, authenticated, service_role TO check_login WITH INHERIT FALSE")
        wait(lambda: self.bucket_exists(), "the S3 server is ready")

    def stop(self):
        subprocess.run(["docker", "rm", "--force", "--volumes", self.postgres, self.s3], capture_output=True)

    def port(self, container, port):
        return int(run("docker", "port", container, port).split(":")[-1])

    def sql(self, statement):
        run("docker", "exec", self.postgres, "psql", "-qXU", "postgres", "-v", "ON_ERROR_STOP=1", "-c", statement)

    def bucket_exists(self):
        try:
            self.request("PUT", "")
        except RuntimeError as error:
            return "BucketAlreadyOwnedByYou" in str(error)
        return True

    def request(self, method, path, body=None):
        """Sends a signed request to the S3 server."""
        content = [] if body is None else ["--data-binary", body]
        return run("curl", "-sS", "--fail-with-body", "-X", method, "--aws-sigv4", "aws:amz:us-east-1:s3",
                   "--user", f"{S3_KEY}:{S3_SECRET}", *content, f"http://127.0.0.1:{self.s3_port}/{BUCKET}{path}")


class Disk:
    """Files in STORAGE_PATH."""
    name = "disk"

    def __init__(self, machine, folder):
        self.path = folder / "files"
        self.environment = {"STORAGE_BACKEND": "disk"}
        self.link = None

    def files(self):
        return {str(file.relative_to(self.path)) for file in self.path.rglob("*") if file.is_file()}

    def age(self):
        self.age_folder(self.path)

    @staticmethod
    def age_folder(path):
        old = time.time() - 7200
        for file in path.rglob("*"):
            os.utime(file, (old, old))


class Remote:
    """Files in a folder of the bucket, behind a link that can be slow."""
    name = "s3"

    def __init__(self, machine, folder):
        self.machine, self.path = machine, folder / "files"
        self.prefix = secrets.token_hex(4) + "/"
        self.link = Link(machine.s3_port)
        self.environment = {
            "STORAGE_BACKEND": "s3", "S3_ENDPOINT": f"http://127.0.0.1:{self.link.port}", "S3_REGION": "us-east-1",
            "S3_BUCKET": BUCKET, "S3_PREFIX": self.prefix, "S3_ACCESS_KEY_ID": S3_KEY, "S3_SECRET_ACCESS_KEY": S3_SECRET,
        }

    def keys(self, query):
        answer = self.machine.request("GET", query)
        check("<IsTruncated>true" not in answer, "the S3 server returned only a part of the list")
        return {key.removeprefix(self.prefix) for key in re.findall(r"<Key>([^<]+)</Key>", answer) if key.startswith(self.prefix)}

    def files(self):
        return self.keys("?list-type=2") - {MARK}

    def unfinished(self):
        return self.keys("?uploads=")

    def age(self):
        """Makes the files older than the hour that spares an upload in progress."""
        Disk.age_folder(self.path)
        run("docker", "exec", self.machine.s3, "find", "/data", "-exec", "touch", "-d", f"@{int(time.time()) - 7200}", "{}", "+")

    def mark(self, identifier):
        self.machine.request("PUT", f"/{self.prefix}{MARK}", identifier)

    def unmark(self):
        self.machine.request("DELETE", f"/{self.prefix}{MARK}")


class Server:
    """A storage and its gateway, on a store and a database that can be replaced."""

    def __init__(self, machine, folder, kind):
        folder.mkdir()
        self.machine, self.folder = machine, folder
        self.store = kind(machine, folder)
        self.store.path.mkdir()
        self.database = self.new_database()
        self.key = secrets.token_hex(20)
        self.storage = self.gateway = None
        self.storage_port, self.gateway_port = free_port(), free_port()
        self.secret, self.starts, self.contents = secrets.token_hex(20), 0, {}

    def new_database(self):
        name = "check_" + secrets.token_hex(6)
        self.machine.sql(f"CREATE DATABASE {name}")
        return name

    def backup(self):
        file = f"/tmp/{secrets.token_hex(6)}"
        run("docker", "exec", self.machine.postgres, "pg_dump", "-U", "postgres", "-Fc", "-f", file, self.database)
        return file, dict(self.contents)

    def restore(self, backup):
        """Puts a backup in a new database, and forgets the files sent since."""
        file, contents = backup
        self.stop()
        self.database = self.new_database()
        run("docker", "exec", self.machine.postgres, "pg_restore", "-U", "postgres", "--exit-on-error", "-d", self.database, file)
        self.contents = dict(contents)

    def start(self, **settings):
        self.starts += 1
        self.log = self.folder / f"storage-{self.starts}.log"
        address = f"127.0.0.1:{self.machine.postgres_port}/{self.database}?sslmode=disable"
        self.storage = subprocess.Popen([self.machine.folder / "storage"], stderr=self.log.open("w"), env={
            **self.store.environment, **settings, "PORT": str(self.storage_port), "STORAGE_PATH": str(self.store.path),
            "GATEWAY_SECRET": self.secret, "MAX_FILE_SIZE": str(200 * MIB),
            "DATABASE_URL": f"postgres://check_login:{DATABASE_PASSWORD}@{address}",
            "OWNER_DATABASE_URL": f"postgres://postgres:{DATABASE_PASSWORD}@{address}",
        })
        if self.gateway is None:
            others = {f"{name}_SERVICE_SECRET": secrets.token_hex(20) for name in ("AUTH", "REST", "REALTIME", "META")}
            self.gateway = subprocess.Popen([self.machine.folder / "gateway"], stderr=(self.folder / "gateway.log").open("w"), env={
                **others, "PORT": str(self.gateway_port), "STORAGE_URL": f"http://127.0.0.1:{self.storage_port}",
                "STORAGE_SERVICE_SECRET": self.secret, "SERVICE_ROLE_KEY": self.key, "ANON_KEY": secrets.token_hex(20),
                "JWT_PUBLIC_KEYS": self.machine.public_key,
            })
        wait(self.ready, f"storage is ready, see its log:\n{self.log.read_text()}")

    def ready(self):
        check(self.storage.poll() is None, f"storage stopped:\n{self.log.read_text()}")
        try:
            return self.request("GET", "/healthz")[0] == 200
        except OSError:
            return False

    def stop(self, how=signal.SIGTERM):
        if self.storage:
            self.storage.send_signal(how)
            self.storage.wait(30)
            self.storage = None

    def close(self):
        self.stop(signal.SIGKILL)
        if self.gateway:
            self.gateway.kill()
            self.gateway.wait(30)

    def search(self, **settings):
        """Restarts storage on old files, and returns what its search for orphans logs."""
        self.stop()
        self.store.age()
        self.start(**settings)
        return wait(lambda: next((line for line in self.log.read_text().splitlines() if "orphan files" in line), None),
                    "the search for orphan files logs its result")

    def request(self, method, path, body=None, timeout=60):
        connection = http.client.HTTPConnection("127.0.0.1", self.gateway_port, timeout=timeout)
        try:
            kind = "application/json" if path == "/bucket" else "application/octet-stream"
            connection.request(method, "/storage/v1" + path, body, {"apikey": self.key, "Content-Type": kind})
            answer = connection.getresponse()
            return answer.status, answer.read()
        finally:
            connection.close()

    def create_bucket(self):
        status, answer = self.request("POST", "/bucket", json.dumps({"id": "files"}))
        check(status == 201, f"the bucket is not created: {status} {answer}")

    def upload(self, name, size=1000, timeout=60):
        content = os.urandom(size)
        status, answer = self.request("POST", f"/object/files/{name}", content, timeout)
        check(status == 201, f"{name} is not sent: {status} {answer}")
        self.contents[name] = hashlib.sha256(content).hexdigest()

    def leave(self, name, size, sent):
        """Starts an upload, and returns its connection for the client to close."""
        connection = socket.create_connection(("127.0.0.1", self.gateway_port))
        connection.sendall((f"POST /storage/v1/object/files/{name} HTTP/1.1\r\nHost: check\r\napikey: {self.key}\r\n"
                            f"Content-Type: application/octet-stream\r\nContent-Length: {size}\r\n\r\n").encode())
        connection.sendall(os.urandom(sent))
        return connection

    def check_contents(self):
        """Downloads every file that the database must have."""
        for name, expected in self.contents.items():
            status, content = self.request("GET", f"/object/files/{name}")
            check(status == 200 and hashlib.sha256(content).hexdigest() == expected, f"{name} is lost: {status}")

    def check_only_contents(self):
        check(len(self.store.files()) == len(self.contents), f"{len(self.store.files())} files for {len(self.contents)} objects")
        if self.store.name == "s3":
            check(not self.store.unfinished(), "parts are left in the bucket")
            check(not any(file.is_file() for file in self.store.path.rglob("*")), "a temporary file is left")

    def check_missing(self, name):
        check(self.request("GET", f"/object/files/{name}")[0] == 404, f"{name} can be downloaded")


def interrupted_uploads(server):
    remote = server.store.name == "s3"
    count = len(server.store.files())
    local = lambda: sum(file.is_file() for file in server.store.path.rglob("*"))
    temporary = local()

    connection = server.leave("left.bin", 40 * MIB, 10 * MIB)
    wait(lambda: local() > temporary, "storage receives the file")
    connection.close()
    wait(lambda: local() == temporary, "the temporary file is deleted")
    server.check_missing("left.bin")
    yield "a client that leaves while sending leaves nothing"

    if remote:
        server.store.link.rate = 4_000_000
        connection = server.leave("left.bin", 40 * MIB, 40 * MIB)
        wait(server.store.unfinished, "storage sends the parts")
        connection.close()
        wait(lambda: not server.store.unfinished() and not local(), "the parts are deleted")
        server.check_missing("left.bin")
        yield "a client that leaves during the transfer to the bucket leaves nothing"

    connection = server.leave("cut.bin", 40 * MIB, 40 * MIB if remote else 10 * MIB)
    wait(server.store.unfinished if remote else lambda: local() > temporary, "the upload is under way")
    server.stop(signal.SIGKILL)
    connection.close()
    check(server.store.unfinished() if remote else len(server.store.files()) > count, "the hard stop left nothing to clean")
    if remote:
        server.store.link.rate = None
    line = server.search()
    check("removed orphan files" in line, line)
    server.check_missing("cut.bin")
    server.check_only_contents()
    server.check_contents()
    yield "the search deletes what a hard stop left, and nothing else"


def restore_on_a_bucket(server):
    backup = server.backup()
    files = server.store.files()

    server.stop()
    server.database = server.new_database()
    shutil.rmtree(server.store.path)
    server.store.path.mkdir()
    line = server.search()
    check("orphan files kept" in line and server.store.files() == files, line)
    yield "a new server started before the restore deletes nothing"
    server.restore(backup)
    server.start()
    server.check_contents()
    yield "after the restore, every file downloads with its SHA-256"

    server.upload("since.txt")
    files = server.store.files()
    server.restore(backup)
    line = server.search(S3_MAX_ORPHANS="0")
    check("orphan files kept" in line and server.store.files() == files, line)
    yield "an older backup keeps one newer file with S3_MAX_ORPHANS=0"
    server.stop()
    server.store.unmark()
    line = server.search()
    check("orphan files kept" in line and server.store.files() == files, line)
    server.check_contents()
    yield "an older backup keeps one newer file once the mark is deleted"
    # The last step of the README: the identifier that the log gives.
    identifier = re.search(r"[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}", line)
    check(identifier, f"the log gives no identifier: {line}")
    server.store.mark(identifier[0])
    line = server.search()
    check("removed orphan files" in line, line)
    server.check_only_contents()
    server.check_contents()
    yield "the mark of the log allows the cleaning again"

    for index in range(11):
        server.upload(f"since-{index}.txt")
    files = server.store.files()
    server.restore(backup)
    line = server.search()
    check("orphan files kept" in line and server.store.files() == files, line)
    server.check_contents()
    yield "an older backup keeps more newer files than the limit"


def restore_on_disk(server):
    """Without a mark: the folder belongs to one server, and is restored with its database."""
    backup = server.backup()
    server.stop()
    copy = server.folder / "copy"
    shutil.copytree(server.store.path, copy)
    server.database = server.new_database()
    line = server.search()
    check("removed orphan files" in line and not server.store.files(), line)
    yield "files that an empty database does not know are deleted, as before"

    server.restore(backup)
    shutil.rmtree(server.store.path)
    shutil.copytree(copy, server.store.path)
    server.start()
    server.check_contents()
    yield "after the restore of both, every file downloads with its SHA-256"

    server.upload("since.txt")
    server.restore(backup)
    line = server.search()
    check("removed orphan files" in line, line)
    server.check_only_contents()
    server.check_contents()
    yield "a file newer than the backup is deleted, as before"


def slow_upload(server):
    server.store.link.rate = SLOW_RATE
    started = time.monotonic()
    server.upload("slow.bin", SLOW_SIZE, timeout=900)
    duration = time.monotonic() - started
    server.store.link.rate = None
    check(duration > OLD_GATEWAY_LIMIT, f"the upload only took {duration:.0f} s: this proves nothing")
    server.check_contents()
    yield f"an upload of {duration:.0f} s goes through the gateway"


def scenarios(machine, name, kind, checks):
    server = Server(machine, machine.folder / name, kind)
    try:
        server.start()
        server.create_bucket()
        for index in range(3):
            server.upload(f"small-{index}.txt")
        server.upload("parts.bin", 20 * MIB)
        for scenario in checks:
            for result in scenario(server):
                print(f"ok  {name}: {result}", flush=True)
    except BaseException as error:
        logs = "".join(f"--- {log.name}\n{log.read_text()[-3000:]}" for log in sorted(server.folder.glob("*.log")))
        raise RuntimeError(f"{name}: {error}\n{logs}") from error
    finally:
        server.close()


def main():
    root = Path(__file__).resolve().parents[1]
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--storage", type=Path, default=root, help="source of storage (default: this checkout)")
    parser.add_argument("--gateway", type=Path, default=root.parent / "baseveo-gateway", help="source of the gateway (default: next to it)")
    parser.add_argument("--only", choices=("disk", "s3", "slow"), action="append", help="run only this part; can be repeated")
    options = parser.parse_args()
    parts = {"disk": (Disk, (interrupted_uploads, restore_on_disk)), "s3": (Remote, (interrupted_uploads, restore_on_a_bucket)),
             "slow": (Remote, (slow_upload,))}
    with tempfile.TemporaryDirectory(prefix="check-stores-") as folder:
        machine = Machine(Path(folder), options.storage, options.gateway)
        try:
            machine.start()
            with concurrent.futures.ThreadPoolExecutor() as pool:
                running = {name: pool.submit(scenarios, machine, name, *parts[name]) for name in options.only or parts}
            failures = [str(future.exception()) for future in running.values() if future.exception()]
        finally:
            machine.stop()
    if failures:
        raise SystemExit("\n".join(failures))


if __name__ == "__main__":
    main()
