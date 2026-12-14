package buildcache

import (
	"encoding/json"
	"os"
)

func (o Options) report(s Stats) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(o.Console, consoleFlags, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(append(append([]byte(statsLine), b...), '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	return err
}
