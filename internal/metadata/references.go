package metadata

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type referenceEpisode struct {
	Number int `json:"episode_number"`
	AirDate string `json:"air_date"`
	Name string `json:"name"`
}

type referenceSeason struct {
	Number int `json:"season_number"`
	Count int `json:"episode_count"`
	Name string `json:"name"`
	AirDate string `json:"air_date"`
	Episodes []referenceEpisode `json:"episodes"`
}

func publicSourceURL(base string) string {
	u, err := url.Parse(base); if err != nil { return "" }
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return strings.TrimRight(u.String(), "/")
}

// GetSeriesReference reads every official episode page using the existing host
// authentication and transport. Missing credentials are an availability error.
func (c *TVDBClient) GetSeriesReference(ctx context.Context, id int) (map[string]any, error) {
	if !c.IsConfigured() { return nil, fmt.Errorf("TVDB reference unavailable: host API key not configured") }
	if id <= 0 { return nil, fmt.Errorf("TVDB ID must be positive") }
	seasons := make(map[int]*referenceSeason)
	seen := make(map[[2]int]bool)
	name := ""
	for page := 0; ; page++ {
		if page >= 100 { return nil, fmt.Errorf("TVDB episode pagination exceeds 100 pages") }
		var resp struct {
			Status string `json:"status"`
			Data *struct {
				Name string `json:"name"`
				Episodes *[]struct {
					Season int `json:"seasonNumber"`
					Number int `json:"number"`
					Name string `json:"name"`
					Aired string `json:"aired"`
					SeasonName string `json:"seasonName"`
				} `json:"episodes"`
			} `json:"data"`
			Links struct { Next any `json:"next"` } `json:"links"`
		}
		if err := c.getJSON(ctx, fmt.Sprintf("/series/%d/episodes/official/eng", id), url.Values{"page": {strconv.Itoa(page)}}, &resp); err != nil { return nil, err }
		if resp.Status != "success" || resp.Data == nil || resp.Data.Episodes == nil { return nil, fmt.Errorf("invalid TVDB episode reference response") }
		if resp.Data.Name != "" { name = resp.Data.Name }
		for _, ep := range *resp.Data.Episodes {
			if ep.Season < 0 || ep.Number <= 0 { continue }
			key := [2]int{ep.Season, ep.Number}; if seen[key] { continue }; seen[key] = true
			s := seasons[ep.Season]; if s == nil { s = &referenceSeason{Number: ep.Season, Name: ep.SeasonName}; seasons[ep.Season] = s }
			s.Episodes = append(s.Episodes, referenceEpisode{ep.Number, ep.Aired, ep.Name})
			if ep.Aired != "" && (s.AirDate == "" || ep.Aired < s.AirDate) { s.AirDate = ep.Aired }
		}
		if resp.Links.Next == nil || resp.Links.Next == "" { break }
		var next int
		switch v := resp.Links.Next.(type) {
		case float64: next = int(v)
		case string:
			u, err := url.Parse(v); if err != nil { return nil, fmt.Errorf("invalid TVDB next page") }
			value := u.Query().Get("page"); if value == "" { value = v }
			n, err := strconv.Atoi(value); if err != nil { return nil, fmt.Errorf("invalid TVDB next page") }; next = n
		default: return nil, fmt.Errorf("invalid TVDB next page")
		}
		if next != page+1 { return nil, fmt.Errorf("nonsequential TVDB next page") }
	}
	if len(seasons) == 0 { return nil, fmt.Errorf("TVDB reference contains no numbered episodes") }
	out := make([]referenceSeason, 0, len(seasons))
	for _, s := range seasons {
		sort.Slice(s.Episodes, func(i,j int) bool { return s.Episodes[i].Number < s.Episodes[j].Number }); s.Count = len(s.Episodes); out = append(out, *s)
	}
	sort.Slice(out, func(i,j int) bool { return out[i].Number < out[j].Number })
	return map[string]any{"seasons": out, "name": name, "source_url": publicSourceURL(c.baseURL)}, nil
}

type bangumiReferenceEpisode struct {
	Number int `json:"episode_number"`
	AirDate string `json:"air_date"`
	Name string `json:"name"`
	Sort float64 `json:"sort"`
	Ep float64 `json:"ep"`
}

type bangumiReferenceRelation struct {
	ID int `json:"id"`
	Relation string `json:"relation"`
}

type bangumiReferenceSubject struct {
	ID int `json:"id"`
	Name string `json:"name"`
	NameCN string `json:"name_cn"`
	Date string `json:"date"`
	Platform string `json:"platform"`
	TotalEpisodes int `json:"total_episodes"`
	Eps int `json:"eps"`
	Episodes []bangumiReferenceEpisode `json:"episodes"`
	Relations []bangumiReferenceRelation `json:"relations"`
}

// GetSeriesReference preserves subject identity, relations, and raw sort/ep
// evidence as well as normalized episodes. Only the configured host API is used.
func (c *BangumiClient) GetSeriesReference(ctx context.Context, title string) (map[string]any, error) {
	if c == nil { return nil, fmt.Errorf("Bangumi host provider not configured") }
	title = strings.TrimSpace(title); if title == "" { return nil, fmt.Errorf("Bangumi title is required") }
	var search struct { Data []bangumiReferenceSubject `json:"data"` }
	if err := c.doJSON(ctx, http.MethodPost, "/v0/search/subjects", url.Values{"limit": {"10"}, "offset": {"0"}}, map[string]any{"keyword": title, "filter": map[string]any{"type": []int{2}}}, &search); err != nil { return nil, err }
	if len(search.Data) == 0 { return nil, fmt.Errorf("Bangumi reference not found") }
	id := search.Data[0].ID
	for _, it := range search.Data { if strings.EqualFold(title,it.Name) || strings.EqualFold(title,it.NameCN) { id = it.ID; break } }
	if id <= 0 { return nil, fmt.Errorf("invalid Bangumi subject identity") }
	queue := []int{id}; seen := make(map[int]bool); subjects := make([]bangumiReferenceSubject, 0)
	for len(queue) > 0 {
		if len(seen) >= 100 { return nil, fmt.Errorf("Bangumi sequel graph exceeds 100 subjects") }
		sid := queue[0]; queue = queue[1:]; if seen[sid] { continue }; seen[sid] = true
		var subject bangumiReferenceSubject
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v0/subjects/%d",sid), nil,nil,&subject); err != nil { return nil,err }
		if subject.ID != sid { return nil,fmt.Errorf("invalid Bangumi reference subject") }
		if err := c.doJSON(ctx,http.MethodGet,fmt.Sprintf("/v0/subjects/%d/subjects",sid),nil,nil,&subject.Relations); err != nil { return nil,err }
		for _, rel := range subject.Relations {
			if rel.ID > 0 && (rel.Relation == "续集" || rel.Relation == "前传" || rel.Relation == "续篇" || rel.Relation == "前篇" || rel.Relation == "sequel" || rel.Relation == "prequel") && !seen[rel.ID] { queue = append(queue,rel.ID) }
		}
		for page := 0; ; page++ {
			if page >= 100 { return nil,fmt.Errorf("Bangumi episode pagination exceeds 100 pages") }
			var resp struct {
				Total int `json:"total"`
				Data []struct { Sort float64 `json:"sort"`; Ep float64 `json:"ep"`; Name string `json:"name"`; NameCN string `json:"name_cn"`; AirDate string `json:"airdate"` } `json:"data"`
			}
			if err := c.doJSON(ctx,http.MethodGet,"/v0/episodes",url.Values{"subject_id": {strconv.Itoa(sid)},"type": {"0"},"limit": {"100"},"offset": {strconv.Itoa(page*100)}},nil,&resp); err != nil { return nil,err }
			for _, ep := range resp.Data {
				n := int(ep.Sort); if n <= 0 || float64(n) != ep.Sort { continue }
				subject.Episodes = append(subject.Episodes,bangumiReferenceEpisode{n,ep.AirDate,firstNonEmpty(ep.NameCN,ep.Name),ep.Sort,ep.Ep})
			}
			if (page+1)*100 >= resp.Total || len(resp.Data) < 100 { break }
		}
		sort.Slice(subject.Episodes,func(i,j int) bool { return subject.Episodes[i].Number < subject.Episodes[j].Number })
		if subject.Platform == "TV" || subject.Platform == "WEB" || subject.Platform == "OVA" || subject.Platform == "" { subjects = append(subjects,subject) }
	}
	if len(subjects) == 0 { return nil,fmt.Errorf("Bangumi reference contains no television subjects") }
	sort.Slice(subjects,func(i,j int) bool { if subjects[i].Date != subjects[j].Date { return subjects[i].Date < subjects[j].Date }; return subjects[i].ID < subjects[j].ID })
	seasons := make([]map[string]any,0,len(subjects))
	for i,s := range subjects { seasons = append(seasons,map[string]any{"season_number":i+1,"episode_count":len(s.Episodes),"name":s.Name,"air_date":s.Date,"episodes":s.Episodes,"id":s.ID,"name_cn":s.NameCN,"date":s.Date,"platform":s.Platform}) }
	return map[string]any{"seasons":seasons,"subjects":subjects,"source_url":publicSourceURL(c.baseURL)},nil
}
