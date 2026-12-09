package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aquilax/truncate"
	jsonv2 "github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
)

type VastAiApiResults struct {
	offers      *VastAiRawOffers
	myMachines  *[]VastAiMachine
	myInstances *[]VastAiInstance
	payouts     *PayoutInfo
	ts          time.Time
}

type VastAiMachine struct {
	Id                            int     `json:"id"`
	Hostname                      string  `json:"hostname"`
	Verification                  string  `json:"verification"`
	Listed                        bool    `json:"listed"`
	Reliability                   float64 `json:"reliability2"`
	Timeout                       float64 `json:"timeout"`
	ListedGpuCost                 float64 `json:"listed_gpu_cost"`
	CurrentRentalsOnDemand        int     `json:"current_rentals_on_demand"`
	CurrentRentalsResident        int     `json:"current_rentals_resident"`
	CurrentRentalsRunning         int     `json:"current_rentals_running"`
	CurrentRentalsRunningOnDemand int     `json:"current_rentals_running_on_demand"`
	GpuOccupancy                  string  `json:"gpu_occupancy"`
	InetDown                      float64 `json:"inet_down"`
	InetUp                        float64 `json:"inet_up"`
	NumGpus                       int     `json:"num_gpus"`
	GpuName                       string  `json:"gpu_name"`
	TFlops                        float64 `json:"total_flops"`
	IpAddress                     string  `json:"public_ipaddr"`
}

type VastAiInstance struct {
	Id           int     `json:"id"`
	MachineId    int     `json:"machine_id"`
	ActualStatus string  `json:"actual_status"`
	DphBase      float64 `json:"dph_base"`
	ImageUuid    string  `json:"image_uuid"`
	StartDate    float64 `json:"start_date"`
	IsBid        bool    `json:"is_bid"`
	MinBid       float64 `json:"min_bid"`
	BundleId     *int    `json:"bundle_id"`
	NumGpus      int     `json:"num_gpus"`
	GpuName      string  `json:"gpu_name"`
}

const defaultTimeout = 30 * time.Second
const bundleTimeout = 120 * time.Second
const queryInterval = 5 * time.Second

func getVastAiInfo(masterUrl string) VastAiApiResults {
	result := VastAiApiResults{}

	var err error
	if masterUrl != "" {
		// query offer from master exporter
		err = getRawOffersFromMaster(masterUrl, &result)
	} else {
		// query offers from Vast.ai API
		err = getRawOffersFromApi(&result)
		time.Sleep(queryInterval)
	}
	if err != nil {
		log.Println("ERROR:", err)
	}

	if *apiKey == "" {
		return result
	}

	var response1 struct {
		Machines []VastAiMachine `json:"machines"`
	}
	if err := vastApiCall(&response1, "machines", nil, defaultTimeout); err != nil {
		log.Println("ERROR:", err)
	} else {
		result.myMachines = &response1.Machines
	}
	time.Sleep(queryInterval)

	if instances, err := getMyInstances(); err != nil {
		log.Println("ERROR:", err)
	} else {
		result.myInstances = &instances
	}
	time.Sleep(queryInterval)

	payouts, err := getPayouts()
	if err != nil {
		log.Println("ERROR:", err)
	} else {
		result.payouts = payouts
	}

	return result
}

func (instance *VastAiInstance) isDefaultJob() bool {
	return instance.BundleId == nil
}

// /api/v1/instances/ (v0 returns 410 Gone since Dec 2026) is keyset-paginated: at most
// 25 rows per page, and the next page is requested by passing the previous response's
// `next_token` back as `after_token`. The rows themselves have the same fields as v0.
const instancesPageSize = 25
const instancesMaxPages = 40

func getMyInstances() ([]VastAiInstance, error) {
	rows, err := getMyInstancesRaw()
	if err != nil {
		return nil, err
	}
	instances := make([]VastAiInstance, len(rows))
	for i, row := range rows {
		if err := jsonv2.Unmarshal(row, &instances[i], jsontext.AllowDuplicateNames(true)); err != nil {
			logErrorBody(row)
			return nil, err
		}
	}
	return instances, nil
}

// Returns all pages or an error, never a partial list: the account collector deletes
// the metrics of every instance missing from the list.
func getMyInstancesRaw() ([]jsontext.Value, error) {
	args := url.Values{
		"limit":    {strconv.Itoa(instancesPageSize)},
		"order_by": {jsonArg([]map[string]string{{"col": "id", "dir": "asc"}})},
	}
	var rows []jsontext.Value
	for page := 1; ; page++ {
		var response struct {
			Instances []jsontext.Value `json:"instances"`
			NextToken string           `json:"next_token"`
		}
		if err := vastApiCall(&response, "instances", args, defaultTimeout); err != nil {
			return nil, err
		}
		rows = append(rows, response.Instances...)
		if response.NextToken == "" {
			return rows, nil
		}
		if page >= instancesMaxPages {
			return nil, fmt.Errorf("endpoint /instances: still paginating after %d pages", page)
		}
		args.Set("after_token", response.NextToken)
		time.Sleep(time.Second)
	}
}

// Endpoints served under /api/v1/ instead of /api/v0/.
var apiV1Endpoints = map[string]bool{
	"instances": true,
}

func apiUrl(endpoint string) string {
	version := "v0"
	if apiV1Endpoints[endpoint] {
		version = "v1"
	}
	return "https://console.vast.ai/api/" + version + "/" + endpoint + "/"
}

func vastApiCall(result any, endpoint string, args url.Values, timeout time.Duration) error {
	body, err := vastApiCallRaw(endpoint, args, timeout)
	if err != nil {
		return err
	}

	if endpoint == "bundles" {
		defer timeStage("parse_api")()
	}

	err = jsonv2.Unmarshal(body, result,
		jsontext.AllowDuplicateNames(true),
	)
	if err != nil {
		logErrorBody(body)
		return err
	}
	return nil
}

func vastApiCallRaw(endpoint string, args url.Values, timeout time.Duration) ([]byte, error) {
	if body, ok := readTestData(endpoint); ok {
		return body, nil
	}

	if args == nil {
		args = make(url.Values)
	}
	if *apiKey != "" {
		args.Set("api_key", *apiKey)
	}

	start := time.Now()

	url := apiUrl(endpoint) + "?" + args.Encode()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", *userAgent)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		logErrorBody(body)
		if metrics != nil {
			metrics.ObserveAPIError(endpoint, strconv.Itoa(resp.StatusCode))
		}
		return nil, fmt.Errorf("endpoint /%s returned: %s", endpoint, resp.Status)
	}

	elapsed := time.Since(start)
	log.Println("INFO: GET", redactApiKey(url), "took", elapsed)

	if metrics != nil {
		metrics.ObserveAPIDuration(endpoint, elapsed.Seconds())
		metrics.ObserveAPIResponseSize(endpoint, len(body))
	}

	return body, nil
}

var apiKeyInUrl = regexp.MustCompile(`(api_key=)[^&]*`)

func redactApiKey(url string) string {
	return apiKeyInUrl.ReplaceAllString(url, "${1}REDACTED")
}

func logErrorBody(body []byte) {
	bodyStr := regexp.MustCompile(`\s+`).ReplaceAllString(strings.TrimSpace(string(body)), " ")
	log.Println("ERROR:", truncate.Truncate(bodyStr, 200, "...", truncate.PositionEnd))
}

func boolToFloat(v bool) float64 {
	if v {
		return 1
	}
	return 0
}
