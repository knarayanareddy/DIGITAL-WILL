package storage

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/knarayanareddy/DIGITAL-WILL/internal/audit"
	"golang.org/x/crypto/pbkdf2"
)

type Manifest struct {
	Version       int    `json:"version"`
	CreatedAt     int64  `json:"created_at"`
	DBChecksum    string `json:"db_checksum"`
	SchemaVersion int    `json:"schema_version"`
	Encrypted     bool   `json:"encrypted"`
}

func CreateBackup(db *DB, backupPath, passphrase string) error {
	if backupPath == "" {
		backupPath = filepath.Join(filepath.Dir(db.DBPath()), "backups", fmt.Sprintf("backup-%d.sqlite", time.Now().Unix()))
	}
	backupPath = filepath.Clean(backupPath)
	if err := os.MkdirAll(filepath.Dir(backupPath), 0700); err != nil {
		return fmt.Errorf("failed to create backup directory: %w", err)
	}

	// Use atomic VACUUM INTO for consistent snapshot (parameterized).
	_, vacuumErr := db.Exec("VACUUM INTO ?", backupPath)
	if vacuumErr != nil {
		if _, err := db.Exec("PRAGMA wal_checkpoint(FULL)"); err != nil {
			return fmt.Errorf("wal checkpoint failed: %w", err)
		}
		src, err := os.Open(db.DBPath())
		if err != nil {
			return err
		}
		defer src.Close()

		dst, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			dst.Close()
			os.Remove(backupPath)
			return err
		}
		if err := dst.Close(); err != nil {
			os.Remove(backupPath)
			return err
		}
	}

	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		return err
	}
	checksumBytes := sha256.Sum256(backupData)
	checksum := hex.EncodeToString(checksumBytes[:])

	manifest := Manifest{
		Version:       1,
		CreatedAt:     time.Now().Unix(),
		DBChecksum:    checksum,
		SchemaVersion: 2,
		Encrypted:     passphrase != "",
	}

	manifestBasePath := backupPath
	outputPath := backupPath
	if passphrase != "" {
		salt := make([]byte, 32)
		if _, err := rand.Read(salt); err != nil {
			return err
		}
		key := pbkdf2.Key([]byte(passphrase), salt, 600000, 32, sha256.New)
		defer func() {
			for i := range key {
				key[i] = 0
			}
		}()

		block, err := aes.NewCipher(key)
		if err != nil {
			return err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return err
		}
		nonce := make([]byte, gcm.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return err
		}

		ct := gcm.Seal(nil, nonce, backupData, nil)
		encPath := backupPath + ".enc"
		encData := append(append(append([]byte{}, salt...), nonce...), ct...)
		if err := os.WriteFile(encPath, encData, 0600); err != nil {
			return err
		}
		if err := os.Remove(backupPath); err != nil {
			return err
		}
		outputPath = encPath
	}

	// Manifest stays next to the original backup path so restore works with
	// either the original path or the encrypted path.
	manifestPath := manifestBasePath + ".manifest"
	mb, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(manifestPath, mb, 0600); err != nil {
		return err
	}

	aud := audit.New(db.DB)
	if err := aud.Log(audit.EventBackupCreated, "cli", nil, map[string]interface{}{"path": outputPath, "checksum": checksum}); err != nil {
		return err
	}

	fmt.Printf("Backup created: %s (checksum: %s)\n", outputPath, checksum)
	return nil
}

func RestoreBackup(db *DB, backupPath, passphrase string) error {
	backupPath = filepath.Clean(backupPath)
	manifestPath := backupPath + ".manifest"
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) && strings.HasSuffix(backupPath, ".enc") {
		manifestPath = strings.TrimSuffix(backupPath, ".enc") + ".manifest"
	}
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
		return errors.New("manifest not found")
	}

	var manifest Manifest
	mb, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("failed to read manifest: %w", err)
	}
	if err := json.Unmarshal(mb, &manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	var dbData []byte
	if manifest.Encrypted {
		if passphrase == "" {
			return errors.New("passphrase required for encrypted backup")
		}
		encData, err := os.ReadFile(backupPath)
		if err != nil {
			return fmt.Errorf("failed to read encrypted backup: %w", err)
		}
		if len(encData) < 44 {
			return errors.New("invalid encrypted backup")
		}
		salt := encData[:32]
		nonce := encData[32:44]
		ct := encData[44:]

		key := pbkdf2.Key([]byte(passphrase), salt, 600000, 32, sha256.New)
		defer func() {
			for i := range key {
				key[i] = 0
			}
		}()

		block, err := aes.NewCipher(key)
		if err != nil {
			return err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return err
		}
		if len(nonce) != gcm.NonceSize() {
			return errors.New("invalid encrypted backup nonce")
		}
		plain, err := gcm.Open(nil, nonce, ct, nil)
		if err != nil {
			return errors.New("decryption failed")
		}
		dbData = plain
	} else {
		dbData, err = os.ReadFile(backupPath)
		if err != nil {
			return fmt.Errorf("failed to read backup: %w", err)
		}
	}

	h := sha256.Sum256(dbData)
	if hex.EncodeToString(h[:]) != manifest.DBChecksum {
		return errors.New("checksum mismatch - backup corrupted")
	}

	if err := db.Close(); err != nil {
		return err
	}

	tmpPath := db.DBPath() + ".restore.tmp"
	if err := os.WriteFile(tmpPath, dbData, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, db.DBPath()); err != nil {
		os.Remove(tmpPath)
		return err
	}

	fmt.Println("Backup restored successfully")
	return nil
}
