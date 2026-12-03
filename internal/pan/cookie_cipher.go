package pan

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math/big"
	"slices"
)

// 115's Android download and cloud-download endpoints use the p115cipher
// wire format. Both directions apply the service's public RSA operation.
// See https://github.com/ChenyangGao/p115client/tree/main/modules/p115cipher
var cookieRSAModulus, _ = new(big.Int).SetString("8686980c0f5a24c4b9d43020cd2c22703ff3f450756529058b1cf88f09b8602136477198a6e2683149659bd122c33592fdb5ad47944ad1ea4d36c6b172aad6338c3bb6ac6227502d010993ac967d1aef00f0c8e038de2e4d3bc2ec368af2e9f10a6f1eda4f7262f136420c07c331b871bf139f74f3010e3c4fe57df3afb71683", 16)
var cookieRSAExponent = big.NewInt(65537)
var cookieRequestMask = []byte{0x78, 0x06, 0xad, 0x4c, 0x33, 0x86, 0x5d, 0x18, 0x4c, 0x01, 0x3f, 0x46}
var cookieZeroSeedMask = []byte{0x8d, 0xa5, 0xa5, 0x8d}

// Only every twelfth byte of the protocol's lookup table is used for the response mask.
var cookieResponseTable = [12]byte{0xf0, 0x7d, 0x9b, 0x26, 0x2a, 0x8f, 0xd7, 0xeb, 0x32, 0xba, 0xff, 0x5c}

// The unaligned prefix restarts the repeating mask at a four-byte boundary.
func cookieXOR(data, mask []byte) {
	prefix := len(data) % 4
	for i := 0; i < prefix; i++ {
		data[i] ^= mask[i]
	}
	for i := prefix; i < len(data); i++ {
		data[i] ^= mask[(i-prefix)%len(mask)]
	}
}

func encodeCookiePayload(plain []byte) string {
	data := make([]byte, 16+len(plain))
	copy(data[16:], plain)
	cookieXOR(data[16:], cookieZeroSeedMask)
	slices.Reverse(data[16:])
	cookieXOR(data[16:], cookieRequestMask)
	const blockSize = 128
	var encrypted []byte
	for len(data) > 0 {
		size := min(len(data), blockSize-11)
		block := bytes.Repeat([]byte{2}, blockSize)
		block[0] = 0
		block[blockSize-size-1] = 0
		copy(block[blockSize-size:], data[:size])
		number := new(big.Int).SetBytes(block)
		number.Exp(number, cookieRSAExponent, cookieRSAModulus)
		encrypted = append(encrypted, number.FillBytes(block)...)
		data = data[size:]
	}
	return base64.StdEncoding.EncodeToString(encrypted)
}

func decodeCookiePayload(encoded string) ([]byte, error) {
	cipher, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(cipher) == 0 || len(cipher)%128 != 0 {
		return nil, errors.New("invalid 115 encoded response")
	}
	var data []byte
	for len(cipher) > 0 {
		number := new(big.Int).SetBytes(cipher[:128])
		if number.Cmp(cookieRSAModulus) >= 0 {
			return nil, errors.New("invalid 115 RSA block")
		}
		number.Exp(number, cookieRSAExponent, cookieRSAModulus)
		block := number.FillBytes(make([]byte, 128))
		separator := bytes.IndexByte(block[2:], 0)
		if block[0] != 0 || (block[1] != 1 && block[1] != 2) || separator < 8 {
			return nil, errors.New("invalid 115 response padding")
		}
		data = append(data, block[separator+3:]...)
		cipher = cipher[128:]
	}
	if len(data) < 16 {
		return nil, errors.New("missing 115 response seed")
	}
	mask := make([]byte, 12)
	for i := range mask {
		mask[i] = (data[i] + cookieResponseTable[i]) ^ cookieResponseTable[len(mask)-1-i]
	}
	plain := data[16:]
	cookieXOR(plain, mask)
	slices.Reverse(plain)
	cookieXOR(plain, cookieZeroSeedMask)
	return plain, nil
}
