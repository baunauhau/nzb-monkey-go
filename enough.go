package main

// A post that is all but complete: par2 repairs what is missing, so it goes to the targets
// at once instead of after every other group was read for the last few segments.

import (
	"fmt"
	"strings"
	"time"

	"github.com/Tensai75/nzbparser"
)

const searchOnTimeout = 10 * time.Second

// handedOver is the repairable result already sent to the targets, after which the user
// let the search go on (nil: none).
var handedOver *Result

// repairable reports whether few enough segments are missing and the post's own par2 files
// can make up for them.
func repairable(nzb *nzbparser.Nzb) bool {
	missing, limit := nzb.TotalSegments-nzb.Segments, conf.Nzbcheck.EnoughMissingPercent
	if limit <= 0 || missing <= 0 || nzb.TotalSegments <= 0 || nzb.Files.Len() < nzb.TotalFiles {
		return false
	}
	if percent := float64(missing) / float64(nzb.TotalSegments) * 100; percent >= limit || percent > conf.Nzbcheck.MaxMissingSegmentsPercent {
		return false
	}
	recovery := 0
	for _, f := range nzb.Files {
		name := f.Filename
		if name == "" {
			name = f.Subject
		}
		// (the small index file holds no recovery data)
		if strings.Contains(strings.ToLower(name), ".par2") && len(f.Segments) > 1 {
			recovery += len(f.Segments)
		}
	}
	// a par2 block can be larger than a segment, and the gaps of a volume count as well
	return recovery >= 2*missing+1
}

// searchOn hands a repairable result over and asks whether to search on for the rest.
// Without an answer the program ends.
func searchOn(nzb *nzbparser.Nzb, name string) {
	result := newResult(nzb, name)
	printResult(&result)
	Log.Info("Only %d of %d segments missing and par2 files are there: not searching on for them", result.SegmentsMissing, nzb.TotalSegments)
	ok := pushResult(&result)
	if !ok {
		exit(1)
	}
	if !interactive() {
		exit(0)
	}
	fmt.Printf("\n   Search the other groups for a complete version anyway?\n")
	fmt.Printf("   [y = yes, Enter or %d s without input = no, end the program]: ", int(searchOnTimeout.Seconds()))
	text, answered := inputWithin(searchOnTimeout)
	if !answered {
		fmt.Println()
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "y", "yes", "j", "ja":
	default:
		args.NoWait = true // the countdown has just been
		exit(0)
	}
	handedOver = &result
	Log.Info("Searching on. A complete version would be sent as well: then delete the first one")
	pauseSabnzbd()
}

// betterThanHandedOver: nothing was sent before, or this misses less.
func betterThanHandedOver(r *Result) bool {
	return handedOver == nil || r.FilesMissing == 0 && r.SegmentsMissing < handedOver.SegmentsMissing
}
