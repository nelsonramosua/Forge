"""Runs on the second worker of two_workers.py. It executes the commands of the first container, which arrive over a Unix socket on a shared volume, so they still work while the network is cut."""

import socket
import subprocess

SOCKET = "/peer/socket"


def peer(command):
    """Runs a shell command on the second worker and returns its trimmed output."""
    with socket.socket(socket.AF_UNIX) as client:
        client.connect(SOCKET)
        client.sendall(command.encode())
        client.shutdown(socket.SHUT_WR)
        return client.makefile().read().strip()


if __name__ == "__main__":
    server = socket.socket(socket.AF_UNIX)
    server.bind(SOCKET)
    server.listen()
    while True:
        connection, _ = server.accept()
        with connection:
            command = connection.makefile().read()
            result = subprocess.run(command, shell=True, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            connection.sendall(result.stdout)
