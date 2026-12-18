package wallet_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/johnlrt/deliciouscow/server/internal/wallet"
	"golang.org/x/crypto/sha3"
)

func encodeCNBase58ForTest(raw []byte) string {
	const alpha = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	sizes := [9]int{0, 2, 3, 5, 6, 7, 9, 10, 11}
	var out strings.Builder
	for i := 0; i < len(raw); i += 8 {
		end := i + 8
		if end > len(raw) {
			end = len(raw)
		}
		blk := raw[i:end]
		encLen := sizes[len(blk)]
		var num uint64
		for _, b := range blk {
			num = (num << 8) | uint64(b)
		}
		chars := make([]byte, encLen)
		for j := encLen - 1; j >= 0; j-- {
			chars[j] = alpha[num%58]
			num /= 58
		}
		out.Write(chars)
	}
	return out.String()
}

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

	// Valid-checksum 77-byte (106-char) integrated addresses MUST be rejected (SEC-L1).
	for _, tc := range []struct {
		net string
		tag byte
	}{{"stagenet", 25}, {"mainnet", 19}} {
		raw := make([]byte, 77)
		raw[0] = tc.tag
		binary.BigEndian.PutUint64(raw[65:73], 12345678)
		h := sha3.NewLegacyKeccak256()
		h.Write(raw[:73])
		copy(raw[73:77], h.Sum(nil)[:4])
		intAddr := encodeCNBase58ForTest(raw)
		if len(intAddr) != 106 {
			t.Fatalf("expected 106-char integrated addr, got len=%d", len(intAddr))
		}
		if wallet.ValidateAddressFormat(intAddr, tc.net) {
			t.Fatalf("expected %s integrated address %q rejected", tc.net, intAddr)
		}
	}
}
