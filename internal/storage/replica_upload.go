package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"
)

func (s *Service) SaveReplicaUpload(uploadID string, data []byte) error {
	return requireOne(s.db.Model(&UploadSession{}).Where("upload_id = ? AND status = ?", uploadID, "pending").Update("replica_data", data))
}

func (s *Service) LoadReplicaUpload(uploadID string) ([]byte, error) {
	var session UploadSession
	if err := s.db.Select("*").Where("upload_id = ?", uploadID).Take(&session).Error; err != nil {
		return nil, err
	}
	return session.ReplicaData, nil
}

func (s *Service) ExpiredReplicaUploads() ([]*UploadSession, error) {
	var sessions []*UploadSession
	err := s.db.Select("*").Where("expires_at < ? AND status = ? AND upload_id LIKE ?", time.Now(), "pending", "replica-%").Find(&sessions).Error
	return sessions, err
}

// RecoverStagedReplicas is for exclusive startup only, before any writers
// start. Pending multipart generations (even expired ones) need explicit abort.
func (s *Service) RecoverStagedReplicas() error {
	if !s.ReplicaSchemaReady() {
		return fmt.Errorf("replica schema not migrated")
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var sessions []UploadSession
		if err := tx.Select("upload_id", "replica_data").Where("status = ? AND upload_id LIKE ?", "pending", "replica-%").Find(&sessions).Error; err != nil {
			return err
		}
		keep := make([]string, 0, len(sessions))
		for _, session := range sessions {
			if len(session.ReplicaData) == 0 {
				continue
			}
			var data struct {
				Generation string `json:"generation"`
			}
			if err := json.Unmarshal(session.ReplicaData, &data); err != nil || data.Generation == "" {
				return fmt.Errorf("missing generation for multipart upload %s", session.UploadID)
			}
			keep = append(keep, data.Generation)
		}
		q := tx.Model(&Replica{}).Where("state = ?", staged)
		if len(keep) > 0 {
			q = q.Where("generation NOT IN ?", keep)
		}
		return q.Update("state", cleanup).Error
	})
}
