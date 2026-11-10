package contentfs

import "agentrepo/internal/content"

func ObjectsDir(dir string) string { return content.ObjectsDir(dir) }
func UploadsDir(dir string) string { return content.UploadsDir(dir) }
