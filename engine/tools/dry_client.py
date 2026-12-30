#!/usr/bin/env python3
"""Dry-run client: run the requests listed in a file (one per line, see
uds_client.py) against the engine's socket.

    REQUESTS=<file> dry_client.py <socket>
"""
import os
import sys

sys.argv = [sys.argv[0], sys.argv[1]] + [
    line.strip() for line in open(os.environ["REQUESTS"], encoding="utf-8")
    if line.strip() and not line.startswith("#")]
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import uds_client  # noqa: E402

sys.exit(uds_client.main())
