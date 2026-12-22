package sdnclient

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// HasEndpoint reads ONOS's text representation (served as application/yaml).
// Reject unfamiliar responses rather than mistaking them for an empty network.
func (c *InternalClient) HasEndpoint(network, endpoint string) (bool, error) {
	res, err := c.Session.Get("/vnets/api/" + network)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("read ONOS endpoints: HTTP %d", res.StatusCode)
	}
	return parseEndpoint(res.Body, network, endpoint)
}
func parseEndpoint(body io.Reader, network, endpoint string) (bool, error) {
	scanner := bufio.NewScanner(body)
	var id, section, complete, found bool
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "":
			continue
		case line == "Id: "+network:
			id = true
		case line == "Endpoints:":
			section = true
		case section && (line == "Tunnel Ids:" || strings.HasPrefix(line, "Mirror Port:")):
			complete = true
			section = false
		case section:
			value := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			if !strings.HasPrefix(value, "of:") || !strings.Contains(value, "/") {
				return false, fmt.Errorf("unrecognized ONOS endpoint %q", line)
			}
			found = found || value == endpoint
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	if !id || !complete {
		return false, fmt.Errorf("incomplete ONOS network response for %s", network)
	}
	return found, nil
}
