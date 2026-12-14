package controllers

import (
	"archive/zip"
	"backend/database"
	"backend/models"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	maxMaterialUploadSize int64 = 20 << 20 // 20 MB
	maxTitleLength              = 200
	maxDescriptionLength        = 2000
)

type allowedFileSpec struct {
	fileType string
	mimeType string
}

var allowedMaterialExts = map[string]allowedFileSpec{
	".pdf":  {fileType: "pdf", mimeType: "application/pdf"},
	".ppt":  {fileType: "ppt", mimeType: "application/vnd.ms-powerpoint"},
	".pptx": {fileType: "pptx", mimeType: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
	".jpg":  {fileType: "jpg", mimeType: "image/jpeg"},
	".jpeg": {fileType: "jpg", mimeType: "image/jpeg"},
}

// getMaterialUploadDir returns the directory on the PVC (or local fallback) where materials are stored.
func getMaterialUploadDir() (string, error) {
	baseDir := strings.TrimSpace(os.Getenv("UPLOAD_DIR"))
	if baseDir == "" {
		if info, err := os.Stat("/app/uploads"); err == nil && info.IsDir() {
			baseDir = "/app/uploads"
		} else {
			baseDir = "./uploads"
		}
	}

	materialsDir := filepath.Join(baseDir, "materials")
	absDir, err := filepath.Abs(materialsDir)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(absDir, 0750); err != nil {
		return "", err
	}

	return absDir, nil
}

func extractTeacherID(ctx *gin.Context) (uint, bool) {
	val, exists := ctx.Get("teacherID")
	if !exists {
		return 0, false
	}
	id, ok := val.(uint)
	return id, ok && id > 0
}

func extractStudentID(ctx *gin.Context) (uint, bool) {
	val, exists := ctx.Get("studentID")
	if !exists {
		return 0, false
	}
	id, ok := val.(uint)
	return id, ok && id > 0
}

func generateRandomFilename(ext string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b) + ext, nil
}

func resolveSafeMaterialPath(baseDir, storedName string) (string, error) {
	cleanName := filepath.Base(storedName)
	if cleanName == "." || cleanName == ".." || cleanName == "" || cleanName != storedName {
		return "", errors.New("invalid stored filename")
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}

	target := filepath.Join(absBase, cleanName)
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}

	if !strings.HasPrefix(absTarget, absBase+string(filepath.Separator)) {
		return "", errors.New("path traversal detected")
	}

	return absTarget, nil
}

func sanitizeDownloadFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." {
		return "material"
	}
	replacer := strings.NewReplacer(`"`, "", "\r", "", "\n", "", "\\", "", "/", "")
	cleaned := replacer.Replace(base)
	if cleaned == "" {
		return "material"
	}
	return cleaned
}

// validateMaterialFile validates extension, size, and magic bytes (and zip structure for .pptx).
func validateMaterialFile(fileHeader *multipart.FileHeader) (allowedFileSpec, string, error) {
	if fileHeader.Size <= 0 {
		return allowedFileSpec{}, "", errors.New("uploaded file is empty")
	}
	if fileHeader.Size > maxMaterialUploadSize {
		return allowedFileSpec{}, "", fmt.Errorf("file size exceeds maximum allowed limit of %d MB", maxMaterialUploadSize>>20)
	}

	origName := filepath.Base(fileHeader.Filename)
	ext := strings.ToLower(filepath.Ext(origName))
	spec, ok := allowedMaterialExts[ext]
	if !ok {
		return allowedFileSpec{}, "", errors.New("unsupported file type; allowed types are PDF, PPT, PPTX, and JPG")
	}

	f, err := fileHeader.Open()
	if err != nil {
		return allowedFileSpec{}, "", errors.New("failed to open uploaded file")
	}
	defer f.Close()

	header := make([]byte, 512)
	n, err := io.ReadFull(f, header)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return allowedFileSpec{}, "", errors.New("failed to read file header")
	}
	header = header[:n]

	switch ext {
	case ".pdf":
		if !bytes.HasPrefix(header, []byte("%PDF-")) {
			return allowedFileSpec{}, "", errors.New("invalid PDF file content")
		}
	case ".jpg", ".jpeg":
		if len(header) < 3 || header[0] != 0xFF || header[1] != 0xD8 || header[2] != 0xFF {
			return allowedFileSpec{}, "", errors.New("invalid JPG file content")
		}
	case ".ppt":
		oleMagic := []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
		if !bytes.HasPrefix(header, oleMagic) {
			return allowedFileSpec{}, "", errors.New("invalid PPT file content")
		}
	case ".pptx":
		zipMagic := []byte{0x50, 0x4B, 0x03, 0x04}
		if !bytes.HasPrefix(header, zipMagic) {
			return allowedFileSpec{}, "", errors.New("invalid PPTX file content")
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return allowedFileSpec{}, "", errors.New("failed to validate PPTX archive")
		}
		zr, err := zip.NewReader(f, fileHeader.Size)
		if err != nil {
			return allowedFileSpec{}, "", errors.New("corrupted PPTX archive")
		}
		hasPPTContent := false
		for _, entry := range zr.File {
			// Guard against zip slip / path traversal inside archive entries
			if strings.Contains(entry.Name, "..") || filepath.IsAbs(entry.Name) {
				return allowedFileSpec{}, "", errors.New("unsafe path inside PPTX archive")
			}
			if entry.Name == "[Content_Types].xml" || strings.HasPrefix(entry.Name, "ppt/") {
				hasPPTContent = true
			}
		}
		if !hasPPTContent {
			return allowedFileSpec{}, "", errors.New("file does not appear to be a valid PPTX presentation")
		}
	}

	// TODO(security): Integrate antivirus/malware scanning in a sandbox before permanent storage.
	// TODO(security): Consider Content Disarm and Reconstruction (CDR) for PDF/PPTX to strip active content.

	return spec, ext, nil
}

// CreateMaterial - Upload a new learning material file (PDF, PPT/PPTX, JPG) to the PVC.
func CreateMaterial(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		teacherID, ok := extractTeacherID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		// Enforce maximum request body size (file limit + form fields overhead)
		ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, maxMaterialUploadSize+(1<<20))

		if err := ctx.Request.ParseMultipartForm(maxMaterialUploadSize); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid multipart form or file too large (max 20 MB)"})
			return
		}

		title := strings.TrimSpace(ctx.PostForm("title"))
		description := strings.TrimSpace(ctx.PostForm("description"))
		courseIDStr := strings.TrimSpace(ctx.PostForm("course_id"))

		if title == "" {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "File name (title) is required"})
			return
		}
		if len(title) > maxTitleLength {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Title must be at most %d characters", maxTitleLength)})
			return
		}
		if len(description) > maxDescriptionLength {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Description must be at most %d characters", maxDescriptionLength)})
			return
		}

		courseID64, err := strconv.ParseUint(courseIDStr, 10, 64)
		if err != nil || courseID64 == 0 {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Valid course_id is required"})
			return
		}
		courseID := uint(courseID64)

		// Verify teacher owns the course
		var course models.Course
		if err := handler.DB.First(&course, courseID).Error; err != nil {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "Course not found"})
			return
		}
		if course.TeacherID != teacherID {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You don't have permission to upload materials to this course"})
			return
		}

		fileHeader, err := ctx.FormFile("file")
		if err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Material file is required"})
			return
		}

		spec, ext, err := validateMaterialFile(fileHeader)
		if err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		uploadDir, err := getMaterialUploadDir()
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Storage directory unavailable"})
			return
		}

		storedName, err := generateRandomFilename(ext)
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate secure filename"})
			return
		}

		destPath, err := resolveSafeMaterialPath(uploadDir, storedName)
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Invalid storage path"})
			return
		}

		srcFile, err := fileHeader.Open()
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read uploaded file"})
			return
		}
		defer srcFile.Close()

		dstFile, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0640)
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store file on server"})
			return
		}

		written, copyErr := io.Copy(dstFile, io.LimitReader(srcFile, maxMaterialUploadSize+1))
		closeErr := dstFile.Close()
		if copyErr != nil || closeErr != nil || written > maxMaterialUploadSize {
			_ = os.Remove(destPath)
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to write uploaded file"})
			return
		}

		material := models.LearningMaterial{
			Title:        title,
			Description:  description,
			FileType:     spec.fileType,
			FileURL:      "", // Populated after ID is created
			OriginalName: sanitizeDownloadFilename(fileHeader.Filename),
			StoredName:   storedName,
			MimeType:     spec.mimeType,
			FileSize:     written,
			CourseID:     courseID,
			TeacherID:    teacherID,
		}

		if err := handler.DB.Create(&material).Error; err != nil {
			_ = os.Remove(destPath)
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save material record"})
			return
		}

		material.FileURL = fmt.Sprintf("/api/student/materials/%d/download", material.ID)
		_ = handler.DB.Model(&material).Update("file_url", material.FileURL).Error

		ctx.JSON(http.StatusCreated, gin.H{
			"message":  "Material uploaded successfully",
			"material": material,
		})
	}
}

// GetMaterialsByCourse - Fetch materials for a course (Teacher endpoint).
func GetMaterialsByCourse(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		teacherID, ok := extractTeacherID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		courseID64, err := strconv.ParseUint(ctx.Param("courseId"), 10, 64)
		if err != nil || courseID64 == 0 {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid course ID"})
			return
		}

		var course models.Course
		if err := handler.DB.First(&course, uint(courseID64)).Error; err != nil {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "Course not found"})
			return
		}
		if course.TeacherID != teacherID {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You don't have permission to view materials for this course"})
			return
		}

		var materials []models.LearningMaterial
		if err := handler.DB.Where("course_id = ?", course.ID).Order("created_at DESC").Find(&materials).Error; err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch materials"})
			return
		}

		ctx.JSON(http.StatusOK, materials)
	}
}

// GetStudentCourseMaterials - Fetch materials for a course only if the student is enrolled.
func GetStudentCourseMaterials(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		studentID, ok := extractStudentID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		courseID64, err := strconv.ParseUint(ctx.Param("courseId"), 10, 64)
		if err != nil || courseID64 == 0 {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid course ID"})
			return
		}
		courseID := uint(courseID64)

		var enrollment models.Enrollment
		if err := handler.DB.Where("student_id = ? AND course_id = ? AND status != ?", studentID, courseID, "dropped").First(&enrollment).Error; err != nil {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You must be enrolled in this course to access its materials"})
			return
		}

		var materials []models.LearningMaterial
		if err := handler.DB.Where("course_id = ?", courseID).Order("created_at DESC").Find(&materials).Error; err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch materials"})
			return
		}

		ctx.JSON(http.StatusOK, materials)
	}
}

func serveMaterialFile(ctx *gin.Context, material models.LearningMaterial) {
	if material.StoredName == "" {
		ctx.JSON(http.StatusNotFound, gin.H{"error": "No uploaded file associated with this material"})
		return
	}

	uploadDir, err := getMaterialUploadDir()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Storage directory unavailable"})
		return
	}

	filePath, err := resolveSafeMaterialPath(uploadDir, material.StoredName)
	if err != nil {
		ctx.JSON(http.StatusForbidden, gin.H{"error": "Invalid file path"})
		return
	}

	if _, err := os.Stat(filePath); err != nil {
		ctx.JSON(http.StatusNotFound, gin.H{"error": "Material file not found on server"})
		return
	}

	mimeType := material.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	downloadName := sanitizeDownloadFilename(material.OriginalName)
	if downloadName == "material" && material.FileType != "" {
		downloadName = fmt.Sprintf("material-%d.%s", material.ID, material.FileType)
	}

	disposition := "attachment"
	if ctx.Query("preview") == "1" && (material.FileType == "pdf" || material.FileType == "jpg") {
		disposition = "inline"
	}

	ctx.Header("X-Content-Type-Options", "nosniff")
	ctx.Header("Cache-Control", "no-store")
	ctx.Header("Content-Type", mimeType)
	ctx.Header("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disposition, downloadName))
	ctx.File(filePath)
}

// DownloadTeacherMaterial - Allow the owning teacher to download/preview their uploaded material.
func DownloadTeacherMaterial(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		teacherID, ok := extractTeacherID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		id := ctx.Param("id")
		var material models.LearningMaterial
		if err := handler.DB.First(&material, id).Error; err != nil {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "Material not found"})
			return
		}

		if material.TeacherID != teacherID {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You don't have permission to access this material"})
			return
		}

		serveMaterialFile(ctx, material)
	}
}

// DownloadStudentMaterial - Allow an enrolled student to download/preview a course material.
func DownloadStudentMaterial(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		studentID, ok := extractStudentID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		id := ctx.Param("id")
		var material models.LearningMaterial
		if err := handler.DB.First(&material, id).Error; err != nil {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "Material not found"})
			return
		}

		var enrollment models.Enrollment
		if err := handler.DB.Where("student_id = ? AND course_id = ? AND status != ?", studentID, material.CourseID, "dropped").First(&enrollment).Error; err != nil {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You must be enrolled in this course to access this material"})
			return
		}

		serveMaterialFile(ctx, material)
	}
}

// DeleteMaterial - Delete a learning material and remove its file from PVC.
func DeleteMaterial(handler database.Handler) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		teacherID, ok := extractTeacherID(ctx)
		if !ok {
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}

		id := ctx.Param("id")
		var material models.LearningMaterial
		if err := handler.DB.First(&material, id).Error; err != nil {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "Material not found"})
			return
		}

		if material.TeacherID != teacherID {
			ctx.JSON(http.StatusForbidden, gin.H{"error": "You don't have permission to delete this material"})
			return
		}

		if err := handler.DB.Delete(&material).Error; err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete material"})
			return
		}

		if material.StoredName != "" {
			if uploadDir, err := getMaterialUploadDir(); err == nil {
				if filePath, err := resolveSafeMaterialPath(uploadDir, material.StoredName); err == nil {
					_ = os.Remove(filePath)
				}
			}
		}

		ctx.JSON(http.StatusOK, gin.H{"message": "Material deleted successfully"})
	}
}
