package objectstore

import "errors"

var errForeignSnapshot = errors.New("another machine wrote this snapshot")

// Insert the foreign snapshot after inspection, before the deletion listing.
func lateSnapshotCheck(key string, insert func()) Check {
	return Check{
		Whole: func() error {
			insert()
			return nil
		},
		Key: func(listed string) error {
			if listed == key {
				return errForeignSnapshot
			}
			return nil
		},
	}
}
