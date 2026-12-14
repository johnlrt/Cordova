package wallet

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/bits"
	"strings"

	"github.com/johnlrt/deliciouscow/server/internal/types"
	"golang.org/x/crypto/sha3"
)

// Wallet defines the isolated Monero wallet RPC boundary (C8).
type Wallet interface {
	Network() string
	ConfirmationsRequired() int
	CreateSubaddress(accountID string) (string, error)
	ValidateAddress(addr string) bool
	MinimumPayoutPiconero() types.Money
}

const cryptonoteBase58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var cryptonoteEncodedBlockSizes = [9]int{0, 2, 3, 5, 6, 7, 9, 10, 11}

func keccak256Sum(data []byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(data)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func encodeCryptonoteBase58(raw []byte) string {
	var out strings.Builder
	for i := 0; i < len(raw); i += 8 {
		end := i + 8
		if end > len(raw) {
			end = len(raw)
		}
		block := raw[i:end]
		encLen := cryptonoteEncodedBlockSizes[len(block)]
		var num uint64
		for _, b := range block {
			num = (num << 8) | uint64(b)
		}
		chars := make([]byte, encLen)
		for j := encLen - 1; j >= 0; j-- {
			rem := num % 58
			num /= 58
			chars[j] = cryptonoteBase58Alphabet[rem]
		}
		out.Write(chars)
	}
	return out.String()
}

func decodeCryptonoteBase58(addr string) ([]byte, bool) {
	if len(addr) != 95 && len(addr) != 106 {
		return nil, false
	}
	var alphaIdx [256]int
	for i := range alphaIdx {
		alphaIdx[i] = -1
	}
	for i := 0; i < len(cryptonoteBase58Alphabet); i++ {
		alphaIdx[cryptonoteBase58Alphabet[i]] = i
	}
	fullBlocks := len(addr) / 11
	remChars := len(addr) % 11
	remBytes := -1
	for b, c := range cryptonoteEncodedBlockSizes {
		if c == remChars {
			remBytes = b
			break
		}
	}
	if remBytes <= 0 {
		return nil, false
	}
	raw := make([]byte, 0, fullBlocks*8+remBytes)
	decodeBlock := func(s string, outBytes int) bool {
		var num uint64
		for i := 0; i < len(s); i++ {
			ch := s[i]
			idx := alphaIdx[ch]
			if idx < 0 {
				return false
			}
			hi, lo := bits.Mul64(num, 58)
			if hi != 0 {
				return false
			}
			sum, carry := bits.Add64(lo, uint64(idx), 0)
			if carry != 0 {
				return false
			}
			num = sum
		}
		if outBytes < 8 {
			maxVal := uint64(1) << (8 * outBytes)
			if num >= maxVal {
				return false
			}
		}
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], num)
		raw = append(raw, buf[8-outBytes:]...)
		return true
	}
	pos := 0
	for i := 0; i < fullBlocks; i++ {
		if !decodeBlock(addr[pos:pos+11], 8) {
			return nil, false
		}
		pos += 11
	}
	if !decodeBlock(addr[pos:], remBytes) {
		return nil, false
	}
	return raw, true
}

// ValidateAddressFormat performs pure-Go Monero Cryptonote Base58 decoding, network tag checking, and Keccak-256 checksum verification.
func ValidateAddressFormat(addr, network string) bool {
	addr = strings.TrimSpace(addr)
	raw, ok := decodeCryptonoteBase58(addr)
	if !ok || len(raw) < 69 {
		return false
	}
	netTag := raw[0]
	switch network {
	case "stagenet":
		// 24: stagenet primary ('5', 69B), 36: stagenet subaddress ('7', 69B), 25: stagenet integrated ('5', 77B)
		if len(raw) == 69 && netTag != 24 && netTag != 36 {
			return false
		}
		if len(raw) == 77 && netTag != 25 {
			return false
		}
		if len(raw) != 69 && len(raw) != 77 {
			return false
		}
	case "mainnet":
		// 18: mainnet primary ('4', 69B), 42: mainnet subaddress ('8', 69B), 19: mainnet integrated ('4', 77B)
		if len(raw) == 69 && netTag != 18 && netTag != 42 {
			return false
		}
		if len(raw) == 77 && netTag != 19 {
			return false
		}
		if len(raw) != 69 && len(raw) != 77 {
			return false
		}
	default:
		return false
	}
	payload := raw[:len(raw)-4]
	want := keccak256Sum(payload)
	return string(want[:4]) == string(raw[len(raw)-4:])
}

type MockWallet struct {
	Net string // "stagenet" or "mainnet"
}

func NewMockWallet(net string) *MockWallet {
	if net == "" {
		net = "stagenet"
	}
	return &MockWallet{Net: net}
}

func (w *MockWallet) Network() string {
	return w.Net
}

func (w *MockWallet) ConfirmationsRequired() int {
	return 10
}

func (w *MockWallet) MinimumPayoutPiconero() types.Money {
	return 10_000_000_000 // 0.01 XMR
}

func (w *MockWallet) CreateSubaddress(accountID string) (string, error) {
	// Deterministic valid Keccak-256 checksummed Cryptonote subaddress for dev/test environments.
	h1 := sha256.Sum256([]byte("cordova-subaddr-spend:" + w.Net + ":" + accountID))
	h2 := sha256.Sum256([]byte("cordova-subaddr-view:" + w.Net + ":" + accountID))
	raw := make([]byte, 69)
	if w.Net == "mainnet" {
		raw[0] = 42 // mainnet subaddress ('8'...)
	} else {
		raw[0] = 36 // stagenet subaddress ('7'...)
	}
	copy(raw[1:33], h1[:])
	copy(raw[33:65], h2[:])
	chk := keccak256Sum(raw[:65])
	copy(raw[65:69], chk[:4])
	return encodeCryptonoteBase58(raw), nil
}

func (w *MockWallet) ValidateAddress(addr string) bool {
	return ValidateAddressFormat(addr, w.Net)
}

func FakeTxID(seed string) string {
	h := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(h[:])
}
