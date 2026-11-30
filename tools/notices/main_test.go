package main

import (
	"slices"
	"testing"
)

func TestDetect(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"Permission is hereby granted, free of charge, to any person obtaining a copy of this software", []string{"MIT"}},
		{"Mozilla Public License Version 2.0\n\"Secondary License\" means either the GNU General Public License, Version 2.0, the GNU Lesser General Public License, Version 2.1, the GNU Affero General Public License, Version 3.0, or any later versions of those licenses.", []string{"MPL-2.0"}},
		{"GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991", []string{"GPL/LGPL/AGPL (check version)"}},
		{"                    GNU AFFERO GENERAL PUBLIC LICENSE\n                       Version 3, 19 November 2007\n\n  only occasionally and noncommercially\n  13. Use with the GNU General Public License.", []string{"AGPL-3.0"}},
		{"GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 1, March 2002", []string{"GPL/LGPL/AGPL (check version)"}},
		{"The Software shall be used for Good, not Evil.", []string{"JSON (good, not evil)"}},
		{"Redistribution and use in source and binary forms, with or without modification, are permitted", []string{"BSD-2-Clause"}},
	}
	for _, c := range cases {
		if got := detect(c.text); !slices.Equal(got, c.want) {
			t.Errorf("detect(%.40q) = %v, want %v", c.text, got, c.want)
		}
	}
}

func TestClassifyRejects(t *testing.T) {
	gpl := []licenseText{{"LICENSE", "GNU GENERAL PUBLIC LICENSE Version 2"}}
	if _, bad := classify(&component{name: "x@v1"}, gpl); bad == "" {
		t.Error("GPL text was accepted")
	}
	if _, bad := classify(&component{name: "x@v1"}, []licenseText{{"LICENSE", "all rights reserved"}}); bad == "" {
		t.Error("unrecognised license was accepted")
	}
	if _, bad := classify(&component{name: "x@v1"}, []licenseText{{"NOTICE", "Copyright Foo"}, {"LICENSE", "Apache License\nVersion 2.0"}}); bad != "" {
		t.Errorf("NOTICE without a license text was rejected: %s", bad)
	}
}
