#!/usr/bin/env python3
"""
Prints READY and waits for the gate file without calling CUDA, then makes its first CUDA calls,
copying through pinned host memory. With fork, they are made by a child forked without exec.

Usage: first-cuda-call-after-restore.py [fork] <gate>
"""

import ctypes
import os
import sys
import time

cuda = ctypes.CDLL('libcuda.so.1')


def check(name, *args):
    result = getattr(cuda, name)(*args)
    if result:
        raise RuntimeError(f'{name} returned {result}')


def use_gpu():
    device, context, pointer = ctypes.c_int(), ctypes.c_void_p(), ctypes.c_uint64()
    host = ctypes.c_void_p()
    check('cuInit', 0)
    check('cuDeviceGet', ctypes.byref(device), 0)
    check('cuDevicePrimaryCtxRetain', ctypes.byref(context), device)
    check('cuCtxSetCurrent', context)
    check('cuMemAlloc_v2', ctypes.byref(pointer), ctypes.c_size_t(4))
    check('cuMemHostAlloc', ctypes.byref(host), ctypes.c_size_t(4), 0)
    ctypes.c_uint32.from_address(host.value).value = 42
    check('cuMemcpyHtoD_v2', pointer, host, ctypes.c_size_t(4))
    value = ctypes.c_uint32()
    check('cuMemcpyDtoH_v2', ctypes.byref(value), pointer, ctypes.c_size_t(4))
    if value.value != 42:
        raise RuntimeError(f'copied {value.value} through pinned memory, want 42')


gate = sys.argv[-1]
print('READY', flush=True)
while not os.path.exists(gate):
    time.sleep(0.1)

if len(sys.argv) > 2:
    pid = os.fork()
    if pid == 0:
        try:
            use_gpu()
        except Exception as error:
            print(error, file=sys.stderr)
            os._exit(1)
        os._exit(0)
    code = os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1])
    if code:
        sys.exit(f'child exited with {code}')
else:
    use_gpu()
