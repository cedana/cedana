#!/usr/bin/env python3
"""
Two threads, of which the main one writes the number of the pass into each page of its memory, in
order, and expects each to have the one of the pass before. So a checkpoint whose pages are not all
of the moment it was taken fails after a restore. The main thread also takes a lock that glibc
refuses to a thread whose id, which the kernel clears as it exits, is gone from its memory.

Usage: memory-passes.py <log>
"""

import ctypes
import mmap
import sys
import threading

PAGES, WORDS = 32768, mmap.PAGESIZE // 8

libc = ctypes.CDLL(None, use_errno=True)
threading.Thread(target=threading.Event().wait, daemon=True).start()
memory = memoryview(mmap.mmap(-1, PAGES * mmap.PAGESIZE)).cast("q")
number = 0
while True:
    number += 1
    for page in range(0, PAGES * WORDS, WORDS):
        if memory[page] != number - 1:
            sys.exit(open(sys.argv[1], "a").write(f"bad page: {memory[page]} in pass {number}\n"))
        memory[page] = number
    error = libc.pthread_rwlock_rdlock(ctypes.create_string_buffer(256))
    if error:
        sys.exit(open(sys.argv[1], "a").write(f"bad lock: {error}\n"))
    open(sys.argv[1], "a").write(f"pass {number}\n")
