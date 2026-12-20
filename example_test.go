//go:build unix

package kevlar

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ExampleNew opens a store, writes a value and reads it back.
func ExampleNew() {
	dir, err := os.MkdirTemp("", "kevlar-example")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(dir)

	st, err := New(dir, GobExt)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer st.Close()

	err = st.Set("user-42", strings.NewReader("alice"))
	if err != nil {
		fmt.Println(err)
		return
	}

	has, err := st.Has("user-42")
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("has:", has)

	rc, err := st.Get("user-42")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("value:", string(data))

	// Output:
	// has: true
	// value: alice
}

// ExampleNew_repair shows the recovery pattern for a crash: New fails with
// ErrRepairRequired when the directory state needs recovery, and the caller
// repairs explicitly. Recovered reports what the repair did.
func ExampleNew_repair() {
	dir, err := os.MkdirTemp("", "kevlar-example")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(dir)

	st, err := New(dir, GobExt)
	if err != nil {
		fmt.Println(err)
		return
	}
	err = st.Set("user-42", strings.NewReader("alice"))
	if err != nil {
		fmt.Println(err)
		return
	}
	err = st.Close()
	if err != nil {
		fmt.Println(err)
		return
	}

	// simulate a crash that tore the log mid-write
	data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
	if err != nil {
		fmt.Println(err)
		return
	}
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), data[:len(data)/2], 0644)
	if err != nil {
		fmt.Println(err)
		return
	}

	st2, err := New(dir, GobExt)
	if errors.Is(err, ErrRepairRequired) {
		st2, err = Repair(dir, GobExt)
		if err != nil {
			fmt.Println(err)
			return
		}
		fmt.Println("recovered:", st2.Recovered().Adopted)
		err = st2.Close()
		if err != nil {
			fmt.Println(err)
			return
		}
	}

	// Output:
	// recovered: [user-42]
}

// ExampleStore_Cut removes a value from the store.
func ExampleStore_Cut() {
	dir, err := os.MkdirTemp("", "kevlar-example")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(dir)

	st, err := New(dir, GobExt)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer st.Close()

	err = st.Set("user-42", strings.NewReader("alice"))
	if err != nil {
		fmt.Println(err)
		return
	}
	err = st.Cut("user-42")
	if err != nil {
		fmt.Println(err)
		return
	}

	has, err := st.Has("user-42")
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("has:", has)

	// Output:
	// has: false
}

// ExampleStore_Verify checks a stored value against the log hash.
func ExampleStore_Verify() {
	dir, err := os.MkdirTemp("", "kevlar-example")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(dir)

	st, err := New(dir, GobExt)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer st.Close()

	err = st.Set("user-42", strings.NewReader("alice"))
	if err != nil {
		fmt.Println(err)
		return
	}

	err = st.Verify("user-42")
	fmt.Println("verify:", err == nil)

	// Output:
	// verify: true
}
