#include "textflag.h"

// func int80(trap, a1, a2, a3 uintptr) int32
TEXT ·int80(SB),NOSPLIT,$0-36
	MOVQ	trap+0(FP), AX
	MOVQ	a1+8(FP), BX
	MOVQ	a2+16(FP), CX
	MOVQ	a3+24(FP), DX
	INT	$0x80
	MOVL	AX, ret+32(FP)
	RET
