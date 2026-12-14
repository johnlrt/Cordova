package wallet_test

import (
	"strings"
	"testing"

	"github.com/johnlrt/deliciouscow/server/internal/wallet"
)

func TestCryptonoteAddressValidation(t *testing.T) {
	stagenetWal := wallet.NewMockWallet("stagenet")
	addr, err := stagenetWal.CreateSubaddress("acct-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(addr) != 95 || (addr[0] != '5' && addr[0] != '7') {
		t.Fatalf("unexpected stagenet address: %q (len=%d)", addr, len(addr))
	}
	if !wallet.ValidateAddressFormat(addr, "stagenet") {
		t.Fatalf("expected valid stagenet address %q", addr)
	}
	if wallet.ValidateAddressFormat(addr, "mainnet") {
		t.Fatalf("expected stagenet address %q to fail mainnet check", addr)
	}

	// Tamper last char -> checksum mismatch
	badChar := "1"
	if addr[len(addr)-1] == '1' {
		badChar = "2"
	}
	tampered := addr[:len(addr)-1] + badChar
	if wallet.ValidateAddressFormat(tampered, "stagenet") {
		t.Fatalf("expected tampered checksum address %q to fail", tampered)
	}

	// Mainnet subaddress check
	mainnetWal := wallet.NewMockWallet("mainnet")
	maddr, err := mainnetWal.CreateSubaddress("acct-1")
	if err != nil {
		t.Fatal(err)
	}
	if !wallet.ValidateAddressFormat(maddr, "mainnet") {
		t.Fatalf("expected valid mainnet address %q", maddr)
	}
	if wallet.ValidateAddressFormat(maddr, "stagenet") {
		t.Fatalf("expected mainnet address to fail stagenet check")
	}

	// Overflow / crafted max Base58 blocks must fail cleanly
	overflow := strings.Repeat("z", 95)
	if wallet.ValidateAddressFormat(overflow, "stagenet") || wallet.ValidateAddressFormat(overflow, "mainnet") {
		t.Fatalf("expected overflow base58 string to fail validation")
	}
}
