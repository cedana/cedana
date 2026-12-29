package signing

// Hasher is the part a plugin may take in signing: it hashes the large files it writes in a
// checkpoint itself, as it writes them, and checks them as it reads them. Signing such a file
// is then signing its small file of hashes, and neither the dump nor the restore reads the
// large file a second time.
type Hasher interface {
	// Dumped waits for the plugin's part of the dump into dir, and returns what it reports of it.
	Dumped(dir string) (Dumped, error)

	// CopyOf returns the file that name is a copy of (whole or in part), when storage may have
	// added name beside a hashed file after the checkpoint was signed.
	CopyOf(name string) (of string, ok bool)

	// Check checks that the hashes of the file name in dir cover it, and with read, also the
	// file's content, and that of its copy ("" when there is none), against them.
	Check(dir, name string, file File, copy string, read bool) error

	// Expect fails the plugin's restore if it does not report proof.
	Expect(proof string)
}

// Dumped is what a plugin reports of its part of a dump. The zero value is of one that hashed
// nothing.
type Dumped struct {
	Hashed map[string]string // the files it hashed, each with the file that holds its hashes
	Proof  string            // what it reports on a restore once it has checked them
	Parent string            // directory of the checkpoint it made this one on top of, if any
}
