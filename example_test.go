//go:build unix

package kevlar

import (
	"fmt"
	"io"
	"os"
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
