package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Tensai75/nzbparser"
)

type easynewsSearchResponse struct {
	Data []easynewsResult `json:"data"`
}

type easynewsResult struct {
	ID        string `json:"0"`
	Date      string `json:"5"`
	Poster    string `json:"7"`
	FileName  string `json:"10"`
	Extension string `json:"11"`
	SetID     string `json:"19"`
	Sig       string `json:"sig"`
	Subject   string `json:"subject"`
}

func easynewsSearch(engine SearchEngine, name string) error {
	searchString := engine.cleanSearchString(args.Header)
	searchURL := engine.searchURL
	if conf.Indexer.UseDate && !args.Time.IsZero() && engine.dateQuery != nil {
		searchURL += engine.dateQuery(args.Time)
	}
	dateOrder := "-"
	if conf.Easynews.OldestResult {
		dateOrder = "%2B"
	}
	searchURL += fmt.Sprintf("&s1=dtime&s1d=%s&s2=nsubject&s2d=%%2B&s3=nrfile&s3d=%%2B", dateOrder)
	if conf.Easynews.SubjectSearchOnly {
		searchURL += "&sbj=" + url.QueryEscape(searchString)
	} else {
		searchURL += "&gps=" + url.QueryEscape(searchString)
	}
	auth := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s:%s", conf.Easynews.Username, conf.Easynews.Password))
	headers := map[string]string{
		"Authorization": "Basic " + auth,
	}
	body, _, err := loadURLWithHeaders(searchURL, headers)
	if err != nil {
		return fmt.Errorf("error calling search URL: %s", err.Error())
	}
	groups, err := checkResponse(body)
	if err != nil {
		return fmt.Errorf("error checking search response: %s", err.Error())
	}
	candidates := easynewsCandidates(groups)
	candidates = mergeCandidates(candidates)
	selected, err := selectSearchCandidate(candidates, readAnswer, os.Stdout)
	if err != nil || len(selected.id) == 0 {
		return err
	}
	nzb, err := loadAndMerge(selected, func(id string) (*nzbparser.Nzb, error) {
		i := slices.IndexFunc(groups, func(g []easynewsResult) bool { return len(g) > 0 && g[0].SetID == id })
		if i < 0 {
			return nil, fmt.Errorf("selected Easynews result was not found")
		}
		formData, contentType, err := makeDownloadFormData(groups[i])
		if err != nil {
			return nil, fmt.Errorf("error creating download form data: %s", err.Error())
		}
		response, _, err := postURLWithHeaders(engine.downloadURL, formData, contentType, headers)
		if err != nil {
			return nil, fmt.Errorf("error calling download URL: %s", err.Error())
		}
		return parseNZB(string(response))
	})
	if err != nil {
		return err
	}
	processResult(nzb, name)
	return nil
}

func easynewsCandidates(groups [][]easynewsResult) []searchCandidate {
	candidates := make([]searchCandidate, len(groups))
	for index, group := range groups {
		var subject string
		var poster string
		for _, item := range group {
			if strings.TrimSpace(item.Subject) != "" {
				subject = item.Subject
			}
			if poster == "" && strings.TrimSpace(item.Poster) != "" {
				poster = strings.TrimSpace(item.Poster)
			}
			if subject != "" && poster != "" {
				break
			}
		}
		date, err := time.Parse("01-02-2006 15:04:05", group[0].Date)
		if err != nil {
			date = time.Time{}
		}
		candidates[index] = searchCandidate{id: []string{group[0].SetID}, date: date, subject: subject, poster: poster}
	}
	return candidates
}

func checkResponse(response []byte) ([][]easynewsResult, error) {
	var responseJSON easynewsSearchResponse

	if err := json.Unmarshal(response, &responseJSON); err != nil {
		Log.Debug("JSON parse error: %s", err.Error())
		Log.Debug("Response body: %s", response)
		return nil, fmt.Errorf("not a valid JSON response")
	}

	if len(responseJSON.Data) == 0 {
		return nil, fmt.Errorf("no results")
	}

	var groupedResults [][]easynewsResult
	groupIndexes := make(map[string]int)

	for _, item := range responseJSON.Data {
		if item.SetID == "" {
			continue
		}
		index, ok := groupIndexes[item.SetID]
		if !ok {
			index = len(groupedResults)
			groupIndexes[item.SetID] = index
			groupedResults = append(groupedResults, nil)
		}
		groupedResults[index] = append(groupedResults[index], item)
	}

	if len(groupedResults) > 0 {
		return groupedResults, nil
	}

	return nil, fmt.Errorf("no results")
}

func makeDownloadFormData(results []easynewsResult) (*bytes.Buffer, string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	if err := writer.WriteField("autoNZB", "1"); err != nil {
		writer.Close()
		return nil, "", err
	}
	for i, item := range results {
		key := fmt.Sprintf("%d&sig=%s", i, item.Sig)
		value := fmt.Sprintf("%s|%s", item.ID, encodeFileName(item.FileName, item.Extension))
		if err := writer.WriteField(key, value); err != nil {
			writer.Close()
			return nil, "", err
		}
	}
	contentType := writer.FormDataContentType()
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body, contentType, nil
}

func encodeFileName(baseName, extension string) string {
	encodedBaseName := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(baseName)), "=")
	encodedExtension := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(extension)), "=")
	return encodedBaseName + ":" + encodedExtension
}
