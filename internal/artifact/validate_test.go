package artifact

import "testing"

func TestValidate_Download(t *testing.T) {
	tests := []struct {
		name    string
		art     *Download
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Download{ID: "dl1", In: "https://example.com/file", Out: "input.txt"},
			wantErr: false,
		},
		{
			name:    "missing id",
			art:     &Download{In: "https://example.com/file", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "missing in (url)",
			art:     &Download{ID: "dl1", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "missing out (path)",
			art:     &Download{ID: "dl1", In: "https://example.com/file"},
			wantErr: true,
		},
		{
			name:    "invalid url scheme",
			art:     &Download{ID: "dl1", In: "ftp://example.com/file", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "valid s3 url",
			art:     &Download{ID: "dl1", In: "s3://bucket/key", Out: "input.txt"},
			wantErr: false,
		},
		{
			name:    "s3 url without key",
			art:     &Download{ID: "dl1", In: "s3://bucket", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "s3 url with profile",
			art:     &Download{ID: "dl1", In: "s3://archive@bucket/key", Out: "input.txt"},
			wantErr: false,
		},
		{
			name:    "s3 url with inline credentials",
			art:     &Download{ID: "dl1", In: "s3://AKID:SECRET@bucket/key", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "s3 url with an upper-case profile",
			art:     &Download{ID: "dl1", In: "s3://Archive@bucket/key", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "s3 url with an empty profile",
			art:     &Download{ID: "dl1", In: "s3://@bucket/key", Out: "input.txt"},
			wantErr: true,
		},
		{
			name:    "path traversal",
			art:     &Download{ID: "dl1", In: "https://example.com/file", Out: "../etc/passwd"},
			wantErr: true,
		},
		{
			name:    "absolute path",
			art:     &Download{ID: "dl1", In: "https://example.com/file", Out: "/etc/passwd"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Upload(t *testing.T) {
	tests := []struct {
		name    string
		art     *Upload
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Upload{ID: "ul1", In: "output.txt", Out: "https://example.com/upload"},
			wantErr: false,
		},
		{
			name:    "missing in (path)",
			art:     &Upload{ID: "ul1", Out: "https://example.com/upload"},
			wantErr: true,
		},
		{
			name:    "missing out (url)",
			art:     &Upload{ID: "ul1", In: "output.txt"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Write(t *testing.T) {
	tests := []struct {
		name    string
		art     *Write
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Write{ID: "w1", In: "{}", Out: "config.json"},
			wantErr: false,
		},
		{
			name:    "missing in (content)",
			art:     &Write{ID: "w1", Out: "config.json"},
			wantErr: true,
		},
		{
			name:    "missing out (path)",
			art:     &Write{ID: "w1", In: "{}"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Read(t *testing.T) {
	tests := []struct {
		name    string
		art     *Read
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Read{ID: "r1", In: "result.json"},
			wantErr: false,
		},
		{
			name:    "missing in (path)",
			art:     &Read{ID: "r1"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Archive(t *testing.T) {
	tests := []struct {
		name    string
		art     *Archive
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.gz", Format: "tar"},
			wantErr: false,
		},
		{
			name:    "missing out (dest)",
			art:     &Archive{ID: "a1", In: "src", Format: "tar"},
			wantErr: true,
		},
		{
			name:    "missing in (path)",
			art:     &Archive{ID: "a1", Out: "src.tar.gz", Format: "tar"},
			wantErr: true,
		},
		{
			name:    "invalid format",
			art:     &Archive{ID: "a1", In: "src", Out: "src.zip", Format: "zip"},
			wantErr: true,
		},
		{
			name:    "tar with gzip and level",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.gz", Format: "tar", Compression: "gzip", Level: 5},
			wantErr: false,
		},
		{
			name:    "tar uncompressed",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar", Format: "tar", Compression: "none"},
			wantErr: false,
		},
		{
			name:    "tar zstd",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.zst", Format: "tar", Compression: "zstd"},
			wantErr: false,
		},
		{
			name:    "tar lz4",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.lz4", Format: "tar", Compression: "lz4"},
			wantErr: false,
		},
		{
			name:    "tar lz4hc",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.lz4", Format: "tar", Compression: "lz4hc"},
			wantErr: false,
		},
		{
			name:    "squashfs lz4hc",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", Compression: "lz4hc"},
			wantErr: false,
		},
		{
			name:    "tar invalid compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar", Format: "tar", Compression: "brotli"},
			wantErr: true,
		},
		{
			name:    "level out of range",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar.gz", Format: "tar", Compression: "gzip", Level: 12},
			wantErr: true,
		},
		{
			name:    "level set without gzip",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar", Format: "tar", Compression: "none", Level: 5},
			wantErr: true,
		},
		{
			name:    "squashfs default compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs"},
			wantErr: false,
		},
		{
			name:    "squashfs explicit compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", Compression: "zstd"},
			wantErr: false,
		},
		{
			name:    "squashfs invalid compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", Compression: "brotli"},
			wantErr: true,
		},
		{
			name:    "squashfs rejects level",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", Compression: "gzip", Level: 5},
			wantErr: true,
		},
		{
			name:    "squashfs valid block size",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", BlockSize: 1 << 20},
			wantErr: false,
		},
		{
			name:    "squashfs block size not power of 2",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", BlockSize: 100000},
			wantErr: true,
		},
		{
			name:    "squashfs block size out of range",
			art:     &Archive{ID: "a1", In: "src", Out: "src.sqfs", Format: "squashfs", BlockSize: 2 << 20},
			wantErr: true,
		},
		{
			name:    "tar rejects block size",
			art:     &Archive{ID: "a1", In: "src", Out: "src.tar", Format: "tar", BlockSize: 1 << 20},
			wantErr: true,
		},
		{
			name:    "erofs default",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs"},
			wantErr: false,
		},
		{
			name:    "erofs explicit none compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", Compression: "none"},
			wantErr: false,
		},
		{
			name:    "erofs lz4",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", Compression: "lz4"},
			wantErr: false,
		},
		{
			name:    "erofs lz4hc",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", Compression: "lz4hc"},
			wantErr: false,
		},
		{
			name:    "erofs rejects unknown compression",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", Compression: "zstd"},
			wantErr: true,
		},
		{
			name:    "erofs rejects level",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", Level: 5},
			wantErr: true,
		},
		{
			name:    "erofs rejects block size",
			art:     &Archive{ID: "a1", In: "src", Out: "src.erofs", Format: "erofs", BlockSize: 1 << 20},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Mount(t *testing.T) {
	tests := []struct {
		name    string
		art     *Mount
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Mount{ID: "m1", In: "data.sqfs", Out: "mnt/data"},
			wantErr: false,
		},
		{
			name:    "missing in (image)",
			art:     &Mount{ID: "m1", Out: "mnt/data"},
			wantErr: true,
		},
		{
			name:    "writable with no in: an empty lower",
			art:     &Mount{ID: "m1", Out: "mnt/data", Writable: true},
			wantErr: false,
		},
		{
			name:    "writable with an invalid in",
			art:     &Mount{ID: "m1", In: "../data.sqfs", Out: "mnt/data", Writable: true},
			wantErr: true,
		},
		{
			name:    "missing out (dir)",
			art:     &Mount{ID: "m1", In: "data.sqfs"},
			wantErr: true,
		},
		{
			name:    "out is the workspace itself",
			art:     &Mount{ID: "m1", In: "data.sqfs", Out: "."},
			wantErr: true,
		},
		{
			name:    "out cleans to the workspace itself",
			art:     &Mount{ID: "m1", In: "data.sqfs", Out: "mnt/.."},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Unarchive(t *testing.T) {
	tests := []struct {
		name    string
		art     *Unarchive
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Unarchive{ID: "ua1", In: "src.tar.gz", Out: "src"},
			wantErr: false,
		},
		{
			name:    "valid with subdir",
			art:     &Unarchive{ID: "ua1", In: "repo.tar.gz", Out: "code", Subdir: "functions/node"},
			wantErr: false,
		},
		{
			name:    "valid with contained symlinks",
			art:     &Unarchive{ID: "ua1", In: "src.tar.gz", Out: "src", SymlinkPolicy: SymlinkPolicyContained},
			wantErr: false,
		},
		{
			name:    "invalid symlink policy",
			art:     &Unarchive{ID: "ua1", In: "src.tar.gz", Out: "src", SymlinkPolicy: "python"},
			wantErr: true,
		},
		{
			name:    "missing out (dest)",
			art:     &Unarchive{ID: "ua1", In: "src.tar.gz"},
			wantErr: true,
		},
		{
			name:    "missing in (path)",
			art:     &Unarchive{ID: "ua1", Out: "src"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_List(t *testing.T) {
	tests := []struct {
		name    string
		art     *List
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &List{ID: "l1", In: "src"},
			wantErr: false,
		},
		{
			name:    "missing in (path)",
			art:     &List{ID: "l1"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidate_Stat(t *testing.T) {
	tests := []struct {
		name    string
		art     *Stat
		wantErr bool
	}{
		{
			name:    "valid",
			art:     &Stat{ID: "s1", In: "result.bin"},
			wantErr: false,
		},
		{
			name:    "missing in (path)",
			art:     &Stat{ID: "s1"},
			wantErr: true,
		},
		{
			name:    "path traversal",
			art:     &Stat{ID: "s1", In: "../escape"},
			wantErr: true,
		},
		{
			name:    "absolute path",
			art:     &Stat{ID: "s1", In: "/etc/passwd"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(0, tt.art)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidatePath(t *testing.T) {
	tests := []struct {
		path    string
		wantErr bool
	}{
		{"file.txt", false},
		{"subdir/file.txt", false},
		{"a/b/c/file.txt", false},
		{"", false},
		{"/absolute/path", true},
		{"../parent", true},
		{"foo/../bar", true},
		{"foo/../../bar", true},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			err := validatePath(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("validatePath(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestValidateURL(t *testing.T) {
	tests := []struct {
		url     string
		wantErr bool
	}{
		{"https://example.com/file", false},
		{"http://example.com/file", false},
		{"https://example.com:8080/path", false},
		{"", false},
		{"ftp://example.com/file", true},
		{"file:///etc/passwd", true},
		{"not-a-url", true},
		{"://missing-scheme", true},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			err := validateURL(tt.url)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateURL(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
			}
		})
	}
}

func TestValidatePersistURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		url     string
		wantErr bool
	}{
		{"s3://bucket/sandboxes/1.tar.gz", false},
		{"s3://profile@bucket/sandboxes/1.tar.gz", false},
		{"https://bucket/sandboxes/1.tar.gz", true},
		{"s3://bucket", true},
		{"s3://bucket/", true},
		{"s3:///key", true},
		{"s3://bucket/sandboxes/", true},
		{"s3://profile:secret@bucket/key", true},
		{"s3://Bad-Profile@bucket/key", true},
		{"s3://bucket/key?versionId=1", true},
		{"s3://bucket/key#part", true},
	}
	for _, tt := range tests {
		if err := ValidatePersistURL(tt.url); (err != nil) != tt.wantErr {
			t.Errorf("ValidatePersistURL(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
		}
	}
}
