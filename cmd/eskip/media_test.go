// Copyright 2015 Zalando SE
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"net/url"
	"testing"
)

func checkMedium(t *testing.T, left, right *medium, testIndex, itemIndex int) {
	if left == nil || right == nil {
		if left != right {
			t.Error("failed to parse medium", testIndex, itemIndex)
		}

		return
	}

	if left.typ != right.typ ||
		left.path != right.path ||
		left.oauthToken != right.oauthToken ||
		left.eskip != right.eskip {
		t.Error("failed to parse medium", testIndex, itemIndex)
	}

	if len(left.urls) == len(right.urls) {
		for k, u := range left.urls {
			if u.String() != right.urls[k].String() {
				t.Error("failed to parse medium urls", testIndex, itemIndex)
			}
		}
	} else {
		t.Error("failed to parse medium urls", testIndex, itemIndex)
	}

	if len(left.ids) == len(right.ids) {
		for k, id := range left.ids {
			if id != right.ids[k] {
				t.Error("failed to parse medium ids", testIndex, itemIndex)
			}
		}
	} else {
		t.Error("failed to parse medium ids", testIndex, itemIndex)
	}
}

func TestValidateSelectMedia(t *testing.T) {
	for i, item := range []struct {
		command command
		media   []*medium
		fail    bool
		err     error
		in      *medium
		out     *medium
	}{{
		// too many inputs
		"check",
		[]*medium{{}, {}},
		true,
		errTooManyInputs,
		nil,
		nil,
	}, {

		// inline ids for check
		"check",
		[]*medium{{typ: inlineIds}},
		true,
		errInvalidInputType,
		nil,
		nil,
	}, {

		// defaults to etcd
		"check",
		nil,
		false,
		nil,
		&medium{
			typ: etcd,
			urls: []*url.URL{
				{Scheme: "http", Host: "127.0.0.1:2379"},
				{Scheme: "http", Host: "127.0.0.1:4001"}},
			path: "/skipper"},
		nil,
	}, {

		// returns input for check
		"check",
		[]*medium{{typ: stdin}},
		false,
		nil,
		&medium{typ: stdin},
		nil,
	}, {

		// returns input for print
		"print",
		[]*medium{{typ: stdin}},
		false,
		nil,
		&medium{typ: stdin},
		nil,
	}, {

		// missing input
		"upsert",
		nil,
		true,
		errMissingInput,
		nil,
		nil,
	}, {

		// too many inputs
		"upsert",
		[]*medium{{typ: stdin}, {typ: file}, {typ: etcd}},
		true,
		errTooManyInputs,
		nil,
		nil,
	}, {

		// ids when not delete
		"upsert",
		[]*medium{{typ: inlineIds}},
		true,
		errInvalidInputType,
		nil,
		nil,
	}, {

		// ids accepted when delete
		"delete",
		[]*medium{{typ: inlineIds}},
		false,
		nil,
		&medium{typ: inlineIds},
		nil,
	}, {

		// missing input
		"delete",
		[]*medium{{typ: innkeeper}},
		true,
		errMissingInput,
		nil,
		nil,
	}, {

		// stdin input should be supported for delete
		"delete",
		[]*medium{{typ: stdin}},
		false,
		nil,
		&medium{typ: stdin},
		nil,
	}, {

		// inlineIds should not be supported
		"upsert",
		[]*medium{{typ: inlineIds}},
		true,
		errInvalidInputType,
		nil,
		nil,
	}, {

		// output defaults to null when write
		"upsert",
		[]*medium{{typ: stdin}},
		false,
		nil,
		&medium{typ: stdin},
		nil,
	}, {

		// input and output specified
		"upsert",
		[]*medium{{
			typ: stdin,
		}, {
			typ: etcd,
			urls: []*url.URL{
				{Scheme: "https", Host: "etcd1.example.org:4242"},
				{Scheme: "https", Host: "etcd2.example.org:4545"}},
			path: "/skipper",
		}},
		false,
		nil,
		&medium{typ: stdin},
		&medium{
			typ: etcd,
			urls: []*url.URL{
				{Scheme: "https", Host: "etcd1.example.org:4242"},
				{Scheme: "https", Host: "etcd2.example.org:4545"}},
			path: "/skipper",
		},
	}} {
		cmdArgs, err := validateSelectMedia(item.command, item.media)
		if item.fail {
			if err == nil {
				t.Error("failed to fail")
			}

			if item.err != nil && err != item.err {
				t.Error("invalid error")
			}
		} else {
			if err != nil {
				t.Error(err)
			}

			checkMedium(t, item.in, cmdArgs.in, i, 0)
			checkMedium(t, item.out, cmdArgs.out, i, 1)
		}
	}
}

func TestValidateSelectWriteDelete(t *testing.T) {
	allTypes := []mediaType{
		stdin,
		file,
		etcd,
		innkeeper,
		inline,
		inlineIds,
		patchPrepend,
		patchPrependFile,
		patchAppend,
		patchAppendFile,
	}

	isOutput := func(mt mediaType) bool {
		return mt == etcd || mt == innkeeper
	}

	isInvalid := func(cmd command, mt mediaType) bool {
		switch mt {
		case patchPrepend, patchPrependFile, patchAppend, patchAppendFile:
			return true
		case inlineIds:
			return cmd != delete
		default:
			return false
		}
	}

	for _, cmd := range []command{upsert, reset, delete} {
		for _, t0 := range allTypes {
			for _, t1 := range allTypes {
				m0, m1 := &medium{typ: t0}, &medium{typ: t1}
				got, err := validateSelectMedia(cmd, []*medium{m0, m1})

				switch {
				case isInvalid(cmd, t0) || isInvalid(cmd, t1):
					if err != errInvalidInputType {
						t.Errorf("cmd=%s media=[%d,%d]: got err=%v, want %v", cmd, t0, t1, err, errInvalidInputType)
					}
				case isOutput(t0) == isOutput(t1):
					if err != errTooManyInputs {
						t.Errorf("cmd=%s media=[%d,%d]: got err=%v, want %v", cmd, t0, t1, err, errTooManyInputs)
					}
				default:
					if err != nil {
						t.Errorf("cmd=%s media=[%d,%d]: unexpected error: %v", cmd, t0, t1, err)
						continue
					}

					wantIn, wantOut := m0, m1
					if isOutput(t0) {
						wantIn, wantOut = m1, m0
					}

					if got.in != wantIn || got.out != wantOut {
						t.Errorf("cmd=%s media=[%d,%d]: got in=%v out=%v, want in=%v out=%v", cmd, t0, t1, got.in, got.out, wantIn, wantOut)
					}
				}
			}
		}
	}
}
