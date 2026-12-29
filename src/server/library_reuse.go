package main

import (
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
)

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// findPublishedAudio returns an already published audio file for the same video,
// extension and MP3 bitrate in the job's Library folder. Re-running a playlist
// would otherwise download, encode and publish the same track again as "(2)".
func (s *jobStore) findPublishedAudio(job *jobState, id string) (mediaFile, bool) {
	if s == nil || !videoID.MatchString(id) {
		return mediaFile{}, false
	}
	extPattern := regexp.QuoteMeta(job.AudioFormat)
	likeSuffix := "%-" + likeEscaper.Replace(id) + "." + job.AudioFormat
	baseFilter := `SELECT li.file_json,li.output_path,li.created_at,li.file_id FROM library_items li
		JOIN library_sources j ON j.source_job_id=li.source_job_id
		WHERE json_extract(li.file_json,'$.mediaType')='audio'
		AND json_extract(li.file_json,'$.publishedAvailable')=1
		AND CAST(COALESCE(json_extract(li.file_json,'$.size'),0) AS INTEGER)>0
		AND li.output_path<>''
		AND `
	var args []any
	if job.AudioFormat == "m4a" {
		// Original audio jobs may save Opus passthrough as .webm when no AAC track exists.
		extPattern = "(?:m4a|webm)"
		baseFilter += `(json_extract(li.file_json,'$.name') LIKE ? ESCAPE '\' OR json_extract(li.file_json,'$.name') LIKE ? ESCAPE '\')`
		args = append(args, likeSuffix, "%-"+likeEscaper.Replace(id)+".webm")
	} else {
		baseFilter += `json_extract(li.file_json,'$.name') LIKE ? ESCAPE '\'`
		args = append(args, likeSuffix)
	}
	pattern := regexp.MustCompile(`^[0-9]{6,}-` + regexp.QuoteMeta(id) + `\.` + extPattern + `$`)
	baseFilter += ` AND j.audio_bitrate=? AND j.download_location=?`
	args = append(args, job.AudioBitrate, job.DownloadLocation)

	haveCursor := false
	var cursorCreatedAt int64
	var cursorFileID string
	for {
		query := baseFilter
		queryArgs := append([]any(nil), args...)
		if haveCursor {
			query += ` AND (li.created_at < ? OR (li.created_at = ? AND li.file_id < ?))`
			queryArgs = append(queryArgs, cursorCreatedAt, cursorCreatedAt, cursorFileID)
		}
		query += ` ORDER BY li.created_at DESC,li.file_id DESC LIMIT 32`
		rows, err := s.db.Query(query, queryArgs...)
		if err != nil {
			return mediaFile{}, false
		}
		scanned := 0
		found := false
		var result mediaFile
		for rows.Next() {
			var data string
			var path sql.NullString
			var createdAt int64
			var fileID string
			if scanErr := rows.Scan(&data, &path, &createdAt, &fileID); scanErr != nil {
				_ = rows.Close()
				return mediaFile{}, false
			}
			scanned++
			haveCursor, cursorCreatedAt, cursorFileID = true, createdAt, fileID
			var file mediaFile
			if json.Unmarshal([]byte(data), &file) != nil || !pattern.MatchString(file.Name) || !file.PublishedAvailable {
				continue
			}
			if path.String != "" {
				file.OutputPath = path.String
			}
			if file.OutputPath == "" || file.Size <= 0 {
				continue
			}
			existing, openErr := openLibraryMedia(job, file)
			if openErr != nil {
				continue
			}
			if existing.Close() != nil {
				continue
			}
			result, found = file, true
			break
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return mediaFile{}, false
		}
		if found {
			return result, true
		}
		if scanned < 32 {
			return mediaFile{}, false
		}
	}
}
