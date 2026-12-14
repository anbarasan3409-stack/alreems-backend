package models

import (
	"time"

	"gorm.io/gorm"
)

type LearningMaterial struct {
	ID           uint           `gorm:"primarykey" json:"id"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	DeletedAt    gorm.DeletedAt `gorm:"index" json:"-"`
	Title        string         `gorm:"not null" json:"title"`
	Description  string         `json:"description"`
	FileType     string         `json:"file_type"`     // pdf, ppt, pptx, jpg, link
	FileURL      string         `gorm:"not null" json:"file_url"`
	OriginalName string         `json:"original_name"` // Sanitized original filename
	StoredName   string         `json:"-"`             // Random UUID filename stored on PVC
	MimeType     string         `json:"mime_type"`     // Validated MIME type
	FileSize     int64          `json:"file_size"`     // Size in bytes
	CourseID     uint           `gorm:"index;not null" json:"course_id"`
	TeacherID    uint           `gorm:"index;not null" json:"teacher_id"`

	Course  Course  `gorm:"foreignKey:CourseID" json:"course,omitempty"`
	Teacher Teacher `gorm:"foreignKey:TeacherID" json:"teacher,omitempty"`
}
