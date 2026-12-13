package api

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

type w5SearchRequest struct {
	Query            string   `json:"query"`
	OriginalFileName string   `json:"originalFileName"`
	City             string   `json:"city"`
	State            string   `json:"state"`
	Country          string   `json:"country"`
	Make             string   `json:"make"`
	Model            string   `json:"model"`
	Type             string   `json:"type"`
	IsFavorite       *bool    `json:"isFavorite"`
	IsArchived       *bool    `json:"isArchived"`
	IsTrashed        *bool    `json:"isTrashed"`
	Visibility       string   `json:"visibility"`
	PersonIDs        []string `json:"personIds"`
	TakenAfter       string   `json:"takenAfter"`
	TakenBefore      string   `json:"takenBefore"`
	Page             int      `json:"page"`
	Size             int      `json:"size"`
	Order            string   `json:"order"`
	WithExif         bool     `json:"withExif"`
}

func (h *Handler) w5SearchFilter(auth *AuthContext, req *w5SearchRequest) store.AssetFilter {
	filter := store.AssetFilter{
		OwnerID:    auth.User.ID,
		Query:      strings.TrimSpace(req.Query),
		Type:       strings.ToUpper(strings.TrimSpace(req.Type)),
		Visibility: strings.TrimSpace(req.Visibility),
		IsFavorite: req.IsFavorite,
		City:       strings.TrimSpace(req.City),
		Country:    strings.TrimSpace(req.Country),
		Make:       strings.TrimSpace(req.Make),
		Model:      strings.TrimSpace(req.Model),
		Order:      strings.TrimSpace(req.Order),
	}
	if filter.Type != "IMAGE" && filter.Type != "VIDEO" {
		filter.Type = ""
	}
	if name := strings.TrimSpace(req.OriginalFileName); name != "" {
		if filter.Query == "" {
			filter.Query = name
		} else {
			filter.Query += " " + name
		}
	}
	if state := strings.TrimSpace(req.State); state != "" && filter.Query == "" {
		filter.Query = state
	}
	if req.IsArchived != nil {
		if *req.IsArchived {
			filter.Visibility = "archive"
		} else if filter.Visibility == "" {
			filter.Visibility = "timeline"
		}
	}
	if req.IsTrashed != nil {
		filter.IsTrashed = req.IsTrashed
	} else {
		notTrashed := false
		filter.IsTrashed = &notTrashed
	}
	if len(req.PersonIDs) > 0 {
		filter.PersonID = req.PersonIDs[0]
	}
	filter.TakenAfter = w5ParseTimePtr(req.TakenAfter)
	filter.TakenBefore = w5ParseTimePtr(req.TakenBefore)
	filter.Page = req.Page
	if filter.Page < 1 {
		filter.Page = 1
	}
	filter.Size = req.Size
	if filter.Size <= 0 {
		filter.Size = 100
	}
	if filter.Size > 1000 {
		filter.Size = 1000
	}
	return filter
}

func (h *Handler) handleSearchMetadata(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SearchRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	h.w5SearchReply(w, auth, &req)
}

func (h *Handler) handleSearchSmart(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SearchRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		// Smart search without a query is a plain listing, as in Immich.
		h.w5SearchReply(w, auth, &req)
		return
	}
	// CLIP text embeddings come from an online worker; the first search may fall
	// back to the text index while the embedding is computed and cached.
	if vec, ok := h.st.TextQueryEmbedding(query, 900*time.Millisecond); ok {
		limit := req.Size
		if limit <= 0 {
			limit = 100
		}
		ids, err := h.st.SmartSearch(auth.User.ID, vec, limit)
		if err == nil && len(ids) > 0 {
			assets, err := h.st.AssetsByIDs(auth.User.ID, ids)
			if err == nil {
				items := make([]map[string]any, 0, len(assets))
				for i := range assets {
					items = append(items, assetToDTO(&assets[i], auth))
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"albums": map[string]any{"total": 0, "count": 0, "items": []any{}, "facets": []any{}},
					"assets": map[string]any{
						"total": len(items), "count": len(items), "items": items,
						"facets": []any{}, "nextPage": nil,
					},
				})
				return
			}
		}
	}
	// No embeddings yet: answer from the text index. The parsed body has to be
	// carried over, because a second read of r.Body yields nothing and an empty
	// request means an unfiltered listing, which returned the whole library.
	h.w5SearchReply(w, auth, &req)
}

func (h *Handler) w5SearchReply(w http.ResponseWriter, auth *AuthContext, req *w5SearchRequest) {
	filter := h.w5SearchFilter(auth, req)
	assets, total, err := h.st.QueryAssets(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	items := make([]map[string]any, 0, len(assets))
	for i := range assets {
		items = append(items, assetToDTO(&assets[i], auth))
	}
	var nextPage any
	if filter.Page*filter.Size < total {
		nextPage = strconv.Itoa(filter.Page + 1)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"albums": map[string]any{
			"total":  0,
			"count":  0,
			"items":  []any{},
			"facets": []any{},
		},
		"assets": map[string]any{
			"total":    total,
			"count":    len(items),
			"items":    items,
			"facets":   []any{},
			"nextPage": nextPage,
		},
	})
}

func (h *Handler) handleSearchExplore(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	cities, err := h.st.GetDistinctCities(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load places")
		return
	}
	// A city name identifies its group on its own unless the library holds that
	// name in more than one country. Passing the country otherwise costs a
	// materialised id set of every asset in it: ~200 ms against ~10 ms, twelve
	// times over, for the same representative asset.
	countriesByCity := make(map[string]map[string]bool, len(cities))
	for _, city := range cities {
		if city.Exif == nil || city.Exif.City == "" {
			continue
		}
		seen := countriesByCity[city.Exif.City]
		if seen == nil {
			seen = make(map[string]bool, 1)
			countriesByCity[city.Exif.City] = seen
		}
		seen[city.Exif.Country] = true
	}
	items := make([]map[string]any, 0, 12)
	notTrashed := false
	for i := 0; i < len(cities) && i < 12; i++ {
		city := cities[i]
		if city.Exif == nil {
			continue
		}
		data := assetToDTO(&cities[i], auth)
		filter := store.AssetFilter{
			OwnerID:   auth.User.ID,
			City:      city.Exif.City,
			IsTrashed: &notTrashed,
			Size:      1,
			Order:     "desc",
			SkipCount: true,
		}
		if len(countriesByCity[city.Exif.City]) > 1 {
			filter.Country = city.Exif.Country
		}
		representatives, _, queryErr := h.st.QueryAssets(filter)
		if queryErr == nil && len(representatives) > 0 {
			data = assetToDTO(&representatives[0], auth)
		}
		items = append(items, map[string]any{
			"value": city.Exif.City,
			"data":  data,
		})
	}
	writeJSON(w, http.StatusOK, []any{
		map[string]any{
			"fieldName": "exifInfo.city",
			"items":     items,
		},
	})
}

func (h *Handler) handleSearchCities(w http.ResponseWriter, r *http.Request) {
	h.w5WriteCities(w, r, "")
}

func (h *Handler) handleSearchPlaces(w http.ResponseWriter, r *http.Request) {
	h.w5WriteCities(w, r, r.URL.Query().Get("name"))
}

func (h *Handler) w5WriteCities(w http.ResponseWriter, r *http.Request, nameFilter string) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	cities, err := h.st.GetDistinctCities(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load cities")
		return
	}
	nameFilter = strings.ToLower(strings.TrimSpace(nameFilter))
	out := make([]map[string]any, 0, len(cities))
	for i := range cities {
		if nameFilter != "" && cities[i].Exif != nil &&
			!strings.Contains(strings.ToLower(cities[i].Exif.City), nameFilter) {
			continue
		}
		out = append(out, assetToDTO(&cities[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleSearchStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SearchRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	filter := h.w5SearchFilter(auth, &req)
	// CountAssets answers the total in one statement. QueryAssets with no page
	// built a full Asset struct for every match and then loaded their EXIF to
	// read none of it: 221k assets and their EXIF rows into Go memory, which was
	// tens of seconds and hundreds of MiB for one number.
	total, err := h.st.CountAssets(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not count assets")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total})
}

func (h *Handler) handleSearchSuggestions(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if query == "" {
		query = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	// SearchSuggestions asks the same question in two small queries: the city
	// counts come from asset_exif's city column, the camera names from the 500
	// most recent assets. The shape this handler used to build — every distinct
	// city with its EXIF struct, then 500 assets with 500 more EXIF structs — was
	// all discarded but three string fields.
	out, err := h.st.SearchSuggestions(auth.User.ID, query, 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load suggestions")
		return
	}
	if out == nil {
		// The app decodes this into a list; null would be a different type.
		out = []string{}
	}
	writeJSON(w, http.StatusOK, out)
}

// mapMarkerDTO is one pin on the map. A struct rather than a map[string]any
// because the map screen asks for every geotagged asset in the library at once,
// so the per-marker allocation a map costs is paid hundreds of thousands of
// times. The location fields are pointers without omitempty: the app reads them
// as null when the exif carried no place name, and dropping the key would make
// the marker unreadable.
type mapMarkerDTO struct {
	ID      string  `json:"id"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	City    *string `json:"city"`
	State   *string `json:"state"`
	Country *string `json:"country"`
}

func (h *Handler) handleMapMarkers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	favorite, _ := w5BoolQuery(r.URL.Query().Get("isFavorite"))
	markers, err := h.st.GetMapMarkers(auth.User.ID, favorite)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load map markers")
		return
	}
	out := make([]mapMarkerDTO, 0, len(markers))
	for _, marker := range markers {
		out = append(out, mapMarkerDTO{
			ID:      marker.AssetID,
			Lat:     marker.Lat,
			Lon:     marker.Lon,
			City:    strOrNil(marker.City),
			State:   strOrNil(marker.State),
			Country: strOrNil(marker.Country),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSearchPerson answers GET /search/person: the people whose name matches
// what was typed in the search box. Immich returns a bare PersonResponseDto
// array here, unlike /people which is paginated.
func (h *Handler) handleSearchPerson(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := r.URL.Query()
	name := strings.TrimSpace(query.Get("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	withHidden, _ := strconv.ParseBool(query.Get("withHidden"))

	// The match happens in SQL. Reading every person and filtering in Go cost a
	// full table scan of 14k+ rows, allocated into structs and thrown away, on
	// every keystroke in the search box. The cap is the endpoint's own: Immich
	// answers with an array, so it has no page cursor, and a thousand rows is
	// already more people than can match a typed name.
	res, err := h.st.ListPeoplePage(auth.User.ID, store.PeopleFilter{
		WithHidden: withHidden,
		Name:       name,
		Page:       1,
		Size:       1000,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not search people")
		return
	}
	dtos := make([]map[string]any, 0, len(res.People))
	for i := range res.People {
		dtos = append(dtos, personToDTO(&res.People[i]))
	}
	writeJSON(w, http.StatusOK, dtos)
}

// handleSearchRandom answers POST /search/random, the shuffle action: one asset
// drawn at random, honouring the same filters as a normal search.
func (h *Handler) handleSearchRandom(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SearchRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	filter := store.AssetFilter{
		OwnerID:    auth.User.ID,
		PersonIDs:  req.PersonIDs,
		Type:       strings.ToUpper(strings.TrimSpace(req.Type)),
		IsFavorite: req.IsFavorite,
		City:       strings.TrimSpace(req.City),
		Country:    strings.TrimSpace(req.Country),
	}
	if req.Size > 0 {
		// The 3.4.2 contract answers with a single asset; size only ever narrows
		// the pool in newer clients, so it does not change the shape here.
		filter.Size = req.Size
	}
	asset, err := h.st.RandomAsset(filter)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no assets found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not pick a random asset")
		return
	}
	writeJSON(w, http.StatusOK, assetToDTO(asset, auth))
}

func (h *Handler) handleMemories(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	now := time.Now().UTC()
	assets, err := h.st.ListMemoriesOnThisDay(auth.User.ID, int(now.Month()), now.Day())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load memories")
		return
	}
	byYear := make(map[int][]store.Asset, 4)
	for _, asset := range assets {
		year := asset.FileCreatedAt.UTC().Year()
		if year == 0 {
			continue
		}
		byYear[year] = append(byYear[year], asset)
	}
	years := make([]int, 0, len(byYear))
	for year := range byYear {
		years = append(years, year)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	out := make([]map[string]any, 0, len(years))
	for _, year := range years {
		group := byYear[year]
		dtos := make([]map[string]any, 0, len(group))
		for i := range group {
			dtos = append(dtos, assetToDTO(&group[i], auth))
		}
		yearsAgo := now.Year() - year
		title := fmt.Sprintf("%d years ago", yearsAgo)
		if yearsAgo == 1 {
			title = "1 year ago"
		}
		memoryAt := time.Date(year, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, map[string]any{
			"id":        store.NewUUIDv4(),
			"type":      "ON_THIS_DAY",
			"data":      map[string]any{"year": year, "assets": dtos},
			"createdAt": isoTime(now),
			"updatedAt": isoTime(now),
			"isSaved":   false,
			"memoryAt":  isoTime(memoryAt),
			"seenAt":    nil,
			"showAt":    isoTime(now),
			"title":     title,
			"subtitle":  "",
		})
	}
	// Memories the app created are appended after the synthesised ones, so a
	// memory shows up in the list it was created from.
	stored, err := h.st.ListMemories(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load memories")
		return
	}
	for i := range stored {
		out = append(out, h.w5MemoryDTO(&stored[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}

func w5ParseTimePtr(value string) *time.Time {
	parsed := w5ParseTime(value)
	if parsed.IsZero() {
		return nil
	}
	return &parsed
}
