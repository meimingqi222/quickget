package btinit

import "os"

func init() {
	if _, ok := os.LookupEnv("TORRENT_STORAGE_DEFAULT_FILE_IO"); !ok {
		_ = os.Setenv("TORRENT_STORAGE_DEFAULT_FILE_IO", "classic")
	}
}
