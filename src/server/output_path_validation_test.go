package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateOutputCopyRejectsParentDirectoryPaths(t *testing.T) {
	location := t.TempDir()
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{name: "bare dot", rel: ".", wantErr: true},
		{name: "bare dotdot", rel: "..", wantErr: true},
		{name: "parent prefix", rel: "../x", wantErr: true},
		{name: "leading separator", rel: string(filepath.Separator) + "root.mp4", wantErr: true},
		{name: "nested valid", rel: "Channel/video.mp4"},
		{name: "flat valid", rel: "video.mp4"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			struct {
				name    string
				rel     string
				wantErr bool
			}{name: "windows parent prefix", rel: `..\x`, wantErr: true},
			struct {
				name    string
				rel     string
				wantErr bool
			}{name: "windows volume relative", rel: `C:root.mp4`, wantErr: true},
		)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expected := filepath.Join(location, filepath.FromSlash(test.rel))
			file := mediaFile{
				OutputPath:         expected,
				OutputName:         filepath.Base(expected),
				OutputRelativePath: test.rel,
			}
			j := &jobState{Job: Job{DownloadLocation: location}}
			err := validateOutputCopy(j, file)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateOutputCopy() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestValidateSubtitleOutputCopyRejectsParentDirectoryPaths(t *testing.T) {
	location := t.TempDir()
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{name: "bare dot", rel: ".", wantErr: true},
		{name: "bare dotdot", rel: "..", wantErr: true},
		{name: "parent prefix", rel: "../escape.vtt", wantErr: true},
		{name: "leading separator", rel: string(filepath.Separator) + "escape.vtt", wantErr: true},
		{name: "nested valid", rel: "Channel/video.en.vtt"},
		{name: "flat valid", rel: "video.en.vtt"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			struct {
				name    string
				rel     string
				wantErr bool
			}{name: "windows parent prefix", rel: `..\escape.vtt`, wantErr: true},
			struct {
				name    string
				rel     string
				wantErr bool
			}{name: "windows volume relative", rel: `C:escape.vtt`, wantErr: true},
		)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expected := filepath.Join(location, filepath.FromSlash(test.rel))
			outputName := filepath.Base(expected)
			if outputName != "video.en.vtt" {
				outputName = "video.en.vtt"
			}
			subtitle := subtitleFile{
				Format:             "vtt",
				OutputPath:         expected,
				OutputName:         outputName,
				OutputRelativePath: test.rel,
			}
			j := &jobState{Job: Job{DownloadLocation: location}}
			err := validateSubtitleOutputCopy(j, subtitle)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateSubtitleOutputCopy() error = %v, wantErr %v", err, test.wantErr)
			}
			if test.wantErr && (err == nil || !strings.Contains(err.Error(), "unsafe")) {
				t.Fatalf("validateSubtitleOutputCopy() error = %v, want unsafe path error", err)
			}
		})
	}
}
