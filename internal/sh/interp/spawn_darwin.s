// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

#include "textflag.h"

// Trampolines to the libc functions which spawn_darwin.go uses, and their
// addresses, like those of package syscall.

TEXT libc_posix_spawn_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn(SB)
GLOBL	·libc_posix_spawn_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_addr(SB)/8, $libc_posix_spawn_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_init_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_init(SB)
GLOBL	·libc_posix_spawn_file_actions_init_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_init_addr(SB)/8, $libc_posix_spawn_file_actions_init_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_destroy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_destroy(SB)
GLOBL	·libc_posix_spawn_file_actions_destroy_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_destroy_addr(SB)/8, $libc_posix_spawn_file_actions_destroy_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_adddup2_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_adddup2(SB)
GLOBL	·libc_posix_spawn_file_actions_adddup2_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_adddup2_addr(SB)/8, $libc_posix_spawn_file_actions_adddup2_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_addinherit_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_addinherit_np(SB)
GLOBL	·libc_posix_spawn_file_actions_addinherit_np_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_addinherit_np_addr(SB)/8, $libc_posix_spawn_file_actions_addinherit_np_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_addclose_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_addclose(SB)
GLOBL	·libc_posix_spawn_file_actions_addclose_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_addclose_addr(SB)/8, $libc_posix_spawn_file_actions_addclose_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_addchdir_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_addchdir_np(SB)
GLOBL	·libc_posix_spawn_file_actions_addchdir_np_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_addchdir_np_addr(SB)/8, $libc_posix_spawn_file_actions_addchdir_np_trampoline<>(SB)

TEXT libc_posix_spawn_file_actions_addfchdir_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawn_file_actions_addfchdir_np(SB)
GLOBL	·libc_posix_spawn_file_actions_addfchdir_np_addr(SB), RODATA, $8
DATA	·libc_posix_spawn_file_actions_addfchdir_np_addr(SB)/8, $libc_posix_spawn_file_actions_addfchdir_np_trampoline<>(SB)

TEXT libc_posix_spawnattr_init_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawnattr_init(SB)
GLOBL	·libc_posix_spawnattr_init_addr(SB), RODATA, $8
DATA	·libc_posix_spawnattr_init_addr(SB)/8, $libc_posix_spawnattr_init_trampoline<>(SB)

TEXT libc_posix_spawnattr_destroy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawnattr_destroy(SB)
GLOBL	·libc_posix_spawnattr_destroy_addr(SB), RODATA, $8
DATA	·libc_posix_spawnattr_destroy_addr(SB)/8, $libc_posix_spawnattr_destroy_trampoline<>(SB)

TEXT libc_posix_spawnattr_setflags_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawnattr_setflags(SB)
GLOBL	·libc_posix_spawnattr_setflags_addr(SB), RODATA, $8
DATA	·libc_posix_spawnattr_setflags_addr(SB)/8, $libc_posix_spawnattr_setflags_trampoline<>(SB)

TEXT libc_posix_spawnattr_setpgroup_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawnattr_setpgroup(SB)
GLOBL	·libc_posix_spawnattr_setpgroup_addr(SB), RODATA, $8
DATA	·libc_posix_spawnattr_setpgroup_addr(SB)/8, $libc_posix_spawnattr_setpgroup_trampoline<>(SB)

TEXT libc_setrlimit_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_setrlimit(SB)
GLOBL	·libc_setrlimit_addr(SB), RODATA, $8
DATA	·libc_setrlimit_addr(SB)/8, $libc_setrlimit_trampoline<>(SB)

TEXT libc_sigaction_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sigaction(SB)
GLOBL	·libc_sigaction_addr(SB), RODATA, $8
DATA	·libc_sigaction_addr(SB)/8, $libc_sigaction_trampoline<>(SB)

TEXT libc_posix_spawnattr_setsigdefault_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_posix_spawnattr_setsigdefault(SB)
GLOBL	·libc_posix_spawnattr_setsigdefault_addr(SB), RODATA, $8
DATA	·libc_posix_spawnattr_setsigdefault_addr(SB)/8, $libc_posix_spawnattr_setsigdefault_trampoline<>(SB)
