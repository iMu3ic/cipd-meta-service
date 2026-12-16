#!/usr/bin/env python3
# Fake DNS: answers every A query with the given IP (default 127.0.0.1) (simulates DNS that redirects
# the Google names to cipd-meta-service). Usage: fake-dns.py [port] [ip]
import socket, struct, sys
port = int(sys.argv[1]) if len(sys.argv) > 1 else 5353
ip = [int(x) for x in (sys.argv[2] if len(sys.argv) > 2 else "127.0.0.1").split(".")]
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("127.0.0.1", port))
print("fake DNS on 127.0.0.1:%d" % port, flush=True)
while True:
    q, addr = s.recvfrom(512)
    i = 12
    while q[i] != 0:
        i += 1 + q[i]
    qend = i + 5
    qtype = struct.unpack(">H", q[qend - 4:qend - 2])[0]
    resp = q[:2] + struct.pack(">HHHHH", 0x8180, 1, 1 if qtype == 1 else 0, 0, 0) + q[12:qend]
    if qtype == 1:
        resp += b"\xc0\x0c" + struct.pack(">HHIH", 1, 1, 60, 4) + bytes(ip)
    s.sendto(resp, addr)
