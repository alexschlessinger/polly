//go:build !unix && !windows

package filelock

import "os"

func lock(*os.File) error     { return ErrUnsupported }
func tryLock(*os.File) error  { return ErrUnsupported }
func rLock(*os.File) error    { return ErrUnsupported }
func tryRLock(*os.File) error { return ErrUnsupported }
func unlock(*os.File) error   { return ErrUnsupported }
