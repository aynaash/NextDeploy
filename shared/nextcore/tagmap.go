package nextcore

type ISRRoute struct {
	Path       string   `json:"path"`
	Tags       []string `json:"tags"`
	Revalidate int      `json:"revalidate"`
}

type TagPathMap struct {
	// tag -> list of cloudfront paths to invalidate.
	Tags      map[string][]string `json:"tags"`
	Intervals map[string]int      `json:"intervals"`
}

func BuildTagMap(routes []ISRRoute) TagPathMap {
	tagMap := TagPathMap{
		Tags:      make(map[string][]string),
		Intervals: make(map[string]int),
	}

	for _, route := range routes {
		if route.Revalidate > 0 {
			tagMap.Intervals[route.Path] = route.Revalidate
		}

		for _, tag := range route.Tags {
			tagMap.Tags[tag] = append(tagMap.Tags[tag], route.Path)
		}
	}

	return tagMap
}
