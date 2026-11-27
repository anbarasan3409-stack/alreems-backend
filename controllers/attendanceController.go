package controllers

import (
	"backend/database"
	"backend/models"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm/clause"
)

type AttendanceInput struct {
	StudentID uint   `json:"student_id" binding:"required"`
	Status    string `json:"status" binding:"required"` // present, absent, late
}

type BulkAttendanceInput struct {
	SessionID   uint              `json:"session_id" binding:"required"`
	Attendances []AttendanceInput `json:"attendances" binding:"required"`
}

func MarkAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		var markerID *uint
		if user, exists := ctx.Get("user"); exists {
			if uMap, ok := user.(map[string]interface{}); ok {
				if idFloat, ok := uMap["id"].(float64); ok {
					id := uint(idFloat)
					markerID = &id
				}
			}
		}

		var input BulkAttendanceInput
		if err := ctx.ShouldBindJSON(&input); err != nil {
			ctx.JSON(400, gin.H{"error": err.Error()})
			return
		}

		var session models.Session
		if err := handler.DB.First(&session, input.SessionID).Error; err != nil {
			ctx.JSON(404, gin.H{"error": "Session not found"})
			return
		}

		var attendanceRecords []models.Attendance
		for _, att := range input.Attendances {
			attendanceRecords = append(attendanceRecords, models.Attendance{
				SessionID: input.SessionID,
				StudentID: att.StudentID,
				Status:    att.Status,
				MarkedBy:  markerID,
				Date:      session.StartTime,
			})
		}

		if len(attendanceRecords) == 0 {
			ctx.JSON(400, gin.H{"error": "No attendance records provided"})
			return
		}

		err := handler.DB.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "session_id"}, {Name: "student_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"status", "marked_by", "updated_at"}),
		}).Create(&attendanceRecords).Error

		if err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to mark attendance"})
			return
		}

		ctx.JSON(200, gin.H{"message": "Attendance marked successfully"})
	}
}

// StudentSelfMarkAttendance records a student's attendance when they join a session
func StudentSelfMarkAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		var req struct {
			SessionID uint `json:"session_id" binding:"required"`
			StudentID uint `json:"student_id" binding:"required"`
		}
		if err := ctx.ShouldBindJSON(&req); err != nil {
			ctx.JSON(400, gin.H{"error": "Invalid request: " + err.Error()})
			return
		}

		var session models.Session
		if err := handler.DB.First(&session, req.SessionID).Error; err != nil {
			ctx.JSON(404, gin.H{"error": "Session not found"})
			return
		}

		now := time.Now()
		attDate := session.StartTime
		if attDate.IsZero() {
			attDate = now
		}

		var existing models.Attendance
		err := handler.DB.Where("session_id = ? AND student_id = ?", req.SessionID, req.StudentID).First(&existing).Error
		if err == nil {
			// Student rejoined or re-marked: preserve first JoinedAt, clear LeftAt, update UpdatedAt for segment timing
			if existing.JoinedAt == nil {
				existing.JoinedAt = &now
			}
			existing.Status = "present"
			existing.LeftAt = nil
			if saveErr := handler.DB.Save(&existing).Error; saveErr != nil {
				ctx.JSON(500, gin.H{"error": "Failed to update attendance: " + saveErr.Error()})
				return
			}
			ctx.JSON(200, gin.H{"message": "Attendance recorded successfully", "attendance": existing})
			return
		}

		attendance := models.Attendance{
			SessionID:       req.SessionID,
			StudentID:       req.StudentID,
			Status:          "present",
			Date:            attDate,
			JoinedAt:        &now,
			DurationSeconds: 0,
		}

		if err := handler.DB.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "session_id"}, {Name: "student_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"status", "left_at", "updated_at"}),
		}).Create(&attendance).Error; err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to mark attendance: " + err.Error()})
			return
		}

		ctx.JSON(200, gin.H{"message": "Attendance recorded successfully", "attendance": attendance})
	}
}

// StudentLeaveAttendance records left_at and accumulates total time spent when a student leaves a session
func StudentLeaveAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		var req struct {
			SessionID uint `json:"session_id" binding:"required"`
			StudentID uint `json:"student_id" binding:"required"`
		}
		if err := ctx.ShouldBindJSON(&req); err != nil {
			ctx.JSON(400, gin.H{"error": "Invalid request: " + err.Error()})
			return
		}

		var attendance models.Attendance
		if err := handler.DB.Where("session_id = ? AND student_id = ?", req.SessionID, req.StudentID).First(&attendance).Error; err != nil {
			ctx.JSON(404, gin.H{"error": "Attendance record not found"})
			return
		}

		now := time.Now()
		var segmentStart time.Time
		if attendance.DurationSeconds > 0 && !attendance.UpdatedAt.IsZero() {
			segmentStart = attendance.UpdatedAt
		} else if attendance.JoinedAt != nil {
			segmentStart = *attendance.JoinedAt
		} else if !attendance.CreatedAt.IsZero() {
			segmentStart = attendance.CreatedAt
		} else {
			segmentStart = now
		}

		elapsed := int64(now.Sub(segmentStart).Seconds())
		if elapsed > 0 {
			attendance.DurationSeconds += elapsed
		}
		attendance.LeftAt = &now

		if err := handler.DB.Save(&attendance).Error; err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to record leave time: " + err.Error()})
			return
		}

		ctx.JSON(200, gin.H{"message": "Leave time recorded successfully", "attendance": attendance})
	}
}

// ConcludeSessionAttendances closes all active attendance records (where left_at IS NULL)
// for a session when the instructor ends or leaves the session.
func ConcludeSessionAttendances(handler database.Handler, sessionID uint) {
	var openAttendances []models.Attendance
	if err := handler.DB.Where("session_id = ? AND left_at IS NULL", sessionID).Find(&openAttendances).Error; err != nil {
		return
	}

	now := time.Now()
	for i := range openAttendances {
		att := &openAttendances[i]
		var segmentStart time.Time
		if att.DurationSeconds > 0 && !att.UpdatedAt.IsZero() {
			segmentStart = att.UpdatedAt
		} else if att.JoinedAt != nil {
			segmentStart = *att.JoinedAt
		} else if !att.CreatedAt.IsZero() {
			segmentStart = att.CreatedAt
		} else {
			segmentStart = now
		}

		elapsed := int64(now.Sub(segmentStart).Seconds())
		if elapsed > 0 {
			att.DurationSeconds += elapsed
		}
		att.LeftAt = &now
		_ = handler.DB.Save(att).Error
	}
}

func GetSessionAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		sessionID := ctx.Param("sessionId")
		var attendances []models.Attendance

		if err := handler.DB.Preload("Student").Where("session_id = ?", sessionID).Find(&attendances).Error; err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to fetch attendance"})
			return
		}

		ctx.JSON(200, attendances)
	}
}

// GetCourseAttendance returns all attendance records and session count for a course
func GetCourseAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		courseID := ctx.Param("courseId")

		var sessions []models.Session
		if err := handler.DB.Where("course_id = ?", courseID).Find(&sessions).Error; err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to fetch course sessions"})
			return
		}

		sessionIDs := make([]uint, 0, len(sessions))
		for _, s := range sessions {
			sessionIDs = append(sessionIDs, s.ID)
		}

		attendances := make([]models.Attendance, 0)
		if len(sessionIDs) > 0 {
			if err := handler.DB.Preload("Student").Preload("Session").Where("session_id IN ?", sessionIDs).Order("date desc").Find(&attendances).Error; err != nil {
				ctx.JSON(500, gin.H{"error": "Failed to fetch course attendance"})
				return
			}
		}

		ctx.JSON(200, gin.H{
			"total_sessions": len(sessions),
			"attendances":    attendances,
		})
	}
}

func GetStudentAttendance(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		studentID := ctx.Param("studentId")
		if studentID == "" {
			studentID = ctx.Param("id")
		}
		
		// If accessing as student, ensure they only get their own or we just use context ID.
		// For simplicity, we assume routes are protected by middleware and param validation.
		if studentID == "" {
			if user, exists := ctx.Get("user"); exists {
				if uMap, ok := user.(map[string]interface{}); ok {
					if idFloat, ok := uMap["id"].(float64); ok {
						// Convert to string or use directly
						var attendances []models.Attendance
						if err := handler.DB.Preload("Session").Where("student_id = ?", uint(idFloat)).Order("date desc").Find(&attendances).Error; err != nil {
							ctx.JSON(500, gin.H{"error": "Failed to fetch attendance"})
							return
						}
						ctx.JSON(200, attendances)
						return
					}
				}
			}
			ctx.JSON(400, gin.H{"error": "Student ID required"})
			return
		}

		var attendances []models.Attendance
		if err := handler.DB.Preload("Session").Preload("Session.Course").Where("student_id = ?", studentID).Order("date desc").Find(&attendances).Error; err != nil {
			ctx.JSON(500, gin.H{"error": "Failed to fetch attendance"})
			return
		}

		ctx.JSON(200, attendances)
	}
}
