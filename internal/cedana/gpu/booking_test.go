package gpu

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Booking a controller that was just terminated fails, and leaves no lock file behind.
func TestBookingAfterTermination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "booking")
	booking, err := newBooking(path)
	if err != nil || !booking.Locked() {
		t.Fatalf("a new booking: %v", err)
	}
	if _, err := newBooking(path); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a second controller of the same id: %v", err)
	}

	// Set free, and booked again
	booking.Unlock()
	if locked, err := booking.TryLock(); !locked || err != nil {
		t.Errorf("booking a free controller: %v, %v", locked, err)
	}

	// As pool.terminate does
	booking.Close()
	os.Remove(path)
	if locked, err := booking.TryLock(); locked || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("booking a terminated controller: %v, %v", locked, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the lock file is back: %v", err)
	}
}
