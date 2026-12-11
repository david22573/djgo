package main

// filterBannedTracks preserves the current track's position in the filtered
// queue, or picks the next surviving track and then the previous one.
func filterBannedTracks(orig []Track, pos int, banned func(t Track) bool) (keep []Track, newPos int) {
	keep = make([]Track, 0, len(orig))
	newPos = -1
	for i, track := range orig {
		if banned(track) {
			continue
		}
		if newPos == -1 && i >= pos {
			newPos = len(keep)
		}
		keep = append(keep, track)
	}
	if newPos == -1 {
		newPos = len(keep) - 1
	}
	return keep, newPos
}
