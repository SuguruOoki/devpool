package sysinfo

import "testing"

func TestConservativeEstimate(t *testing.T) {
	vm := VM{Free: 500 * mb, Speculative: 100 * mb, External: 1100 * mb, Inactive: 1400 * mb, Purgeable: 800 * mb}
	if n := VerificationMemory(vm, 3000); n != 1000 {
		t.Fatal(n)
	}
	if n := VerificationMemory(vm, 700); n != 700 {
		t.Fatal(n)
	}
	vm.Speculative = vm.External + 1
	if n := VerificationMemory(vm, 800); n != 500 {
		t.Fatal(n)
	}
	if n := VerificationMemory(vm, -1); n != 0 {
		t.Fatal(n)
	}
}
