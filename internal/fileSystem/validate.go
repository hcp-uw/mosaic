package fileSystem

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// IsValidContentHash reports whether hash is a lowercase hex SHA-256. Content
// hashes come from peers and end up in shard paths, so anything else is rejected
func IsValidContentHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for index := 0; index < len(hash); index++ {
		character := hash[index]
		isDigit := character >= '0' && character <= '9'
		isHexLetter := character >= 'a' && character <= 'f'
		if !isDigit && !isHexLetter {
			return false
		}
	}
	return true
}

// IsSafeFileName reports whether name can be joined onto ~/Mosaic without
// leaving it or clobbering Mosaic's own dotfiles
func IsSafeFileName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 {
		return false
	}
	if !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	if strings.HasPrefix(name, ".mosaic") || name == ".shards" {
		return false
	}
	return true
}

// AccountIDFromPublicKey matches helpers.DeriveAccountID so a manifest user ID
// can be checked against the key that claims it
func AccountIDFromPublicKey(publicKeyDER []byte) int {
	digest := sha256.Sum256([]byte(hex.EncodeToString(publicKeyDER)))
	return int(binary.BigEndian.Uint32(digest[:4]))
}
