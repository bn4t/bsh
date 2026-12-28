// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

#include "textflag.h"

TEXT libc_getrlimit_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getrlimit(SB)
GLOBL	·libc_getrlimit_addr(SB), RODATA, $8
DATA	·libc_getrlimit_addr(SB)/8, $libc_getrlimit_trampoline<>(SB)
