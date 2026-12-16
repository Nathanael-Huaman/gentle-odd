package sidebar

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type herdrLSTerminal struct {
	Terminal string `json:"terminal"`
	Pane     string `json:"pane"`
}

type herdrLSTab struct {
	ID        string            `json:"id"`
	Active    bool              `json:"active"`
	Terminals []herdrLSTerminal `json:"terminals"`
}

type herdrLSSpace struct {
	ID     string       `json:"id"`
	Active bool         `json:"active"`
	Tabs   []herdrLSTab `json:"tabs"`
}

type herdrLSOutput struct {
	Spaces []herdrLSSpace `json:"spaces"`
}

func isHerdrEnv() bool {
	return strings.TrimSpace(os.Getenv("HC_TERMINAL_ID")) != "" ||
		strings.TrimSpace(os.Getenv("HC_TERMINAL_SOCKET")) != ""
}

func herdrAppBin() string {
	if bin := strings.TrimSpace(os.Getenv("GENTLE_ODD_HERDR_APP_BIN")); bin != "" {
		return bin
	}
	return "herdr-app"
}

func buildSidebarArgv(selfBin, absCwd string, widthSet bool, width int, target sidebarTarget) []string {
	var argv []string
	if pathEnv := strings.TrimSpace(os.Getenv("PATH")); pathEnv != "" {
		argv = append(argv, "/usr/bin/env", "PATH="+pathEnv)
	}
	argv = append(argv, selfBin, "sidebar", "--cwd", absCwd)
	if widthSet {
		argv = append(argv, "--width", strconv.Itoa(width))
	}
	if sid := strings.TrimSpace(target.ScopeID); sid != "" {
		argv = append(argv, "--scope", sid)
	}
	if sess := strings.TrimSpace(target.SessionID); sess != "" {
		argv = append(argv, "--session", sess)
	}
	return argv
}

func collectHerdrTabPanes(terminals []herdrLSTerminal) map[string]struct{} {
	panes := make(map[string]struct{}, len(terminals))
	for _, t := range terminals {
		if p := strings.TrimSpace(t.Pane); p != "" {
			panes[p] = struct{}{}
		}
	}
	return panes
}

func findHerdrLeftPane(lsData []byte, terminalID string) (tabID, leftPane string, existingPanes map[string]struct{}, err error) {
	var ls herdrLSOutput
	if err := json.Unmarshal(lsData, &ls); err != nil {
		return "", "", nil, fmt.Errorf("failed to parse herdr-app ls output: %w", err)
	}

	terminalID = strings.TrimSpace(terminalID)
	if terminalID != "" {
		for _, sp := range ls.Spaces {
			for _, tab := range sp.Tabs {
				for _, term := range tab.Terminals {
					if strings.TrimSpace(term.Terminal) == terminalID {
						pane := strings.TrimSpace(term.Pane)
						if pane == "" {
							return "", "", nil, fmt.Errorf("herdr terminal %q has empty pane id", terminalID)
						}
						return strings.TrimSpace(tab.ID), pane, collectHerdrTabPanes(tab.Terminals), nil
					}
				}
			}
		}
		return "", "", nil, fmt.Errorf("herdr terminal %q not found in herdr-app ls output", terminalID)
	}

	for _, sp := range ls.Spaces {
		if !sp.Active {
			continue
		}
		for _, tab := range sp.Tabs {
			if !tab.Active {
				continue
			}
			for _, term := range tab.Terminals {
				if pane := strings.TrimSpace(term.Pane); pane != "" {
					return strings.TrimSpace(tab.ID), pane, collectHerdrTabPanes(tab.Terminals), nil
				}
			}
		}
	}

	return "", "", nil, fmt.Errorf("no active herdr pane found in herdr-app ls output")
}

func extractHerdrPaneID(splitOut []byte) string {
	var parsed struct {
		Pane   string `json:"pane"`
		ID     string `json:"id"`
		Result *struct {
			Pane string `json:"pane"`
			ID   string `json:"id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(splitOut, &parsed); err != nil {
		return ""
	}
	candidates := []string{parsed.Pane}
	if parsed.Result != nil {
		candidates = append(candidates, parsed.Result.Pane, parsed.Result.ID)
	}
	candidates = append(candidates, parsed.ID)
	for _, candidate := range candidates {
		if id := strings.TrimSpace(candidate); id != "" {
			return id
		}
	}
	return ""
}

func findNewHerdrPane(lsData []byte, tabID, leftPane string, beforePanes map[string]struct{}) string {
	var ls herdrLSOutput
	if err := json.Unmarshal(lsData, &ls); err != nil {
		return ""
	}

	findUniqueNewInTab := func(tab herdrLSTab) (string, bool) {
		var added []string
		seen := make(map[string]struct{})
		for _, term := range tab.Terminals {
			pane := strings.TrimSpace(term.Pane)
			if pane == "" {
				continue
			}
			if _, existed := beforePanes[pane]; existed {
				continue
			}
			if _, dup := seen[pane]; dup {
				continue
			}
			seen[pane] = struct{}{}
			added = append(added, pane)
		}
		if len(added) == 1 {
			return added[0], true
		}
		return "", len(added) > 1
	}

	if tabID != "" {
		for _, sp := range ls.Spaces {
			for _, tab := range sp.Tabs {
				if strings.TrimSpace(tab.ID) == tabID {
					pane, ambiguous := findUniqueNewInTab(tab)
					if pane != "" || ambiguous {
						return pane
					}
				}
			}
		}
	}

	for _, sp := range ls.Spaces {
		for _, tab := range sp.Tabs {
			for _, term := range tab.Terminals {
				if strings.TrimSpace(term.Pane) == leftPane {
					pane, ambiguous := findUniqueNewInTab(tab)
					if pane != "" || ambiguous {
						return pane
					}
				}
			}
		}
	}

	return ""
}

func openHerdrSplit(selfBin, absCwd string, widthSet bool, width, resizePx int, target sidebarTarget) (rightPaneID string, err error) {
	bin := herdrAppBin()
	lsOut, lsErr := splitExecFn(bin, "ls")
	if lsErr != nil {
		detail := sanitizeSingleLine(strings.TrimSpace(string(lsOut)))
		if detail != "" {
			return "", fmt.Errorf("herdr-app ls failed: %w (%s)", lsErr, detail)
		}
		return "", fmt.Errorf("herdr-app ls failed: %w", lsErr)
	}

	tabID, leftPane, beforePanes, err := findHerdrLeftPane(lsOut, os.Getenv("HC_TERMINAL_ID"))
	if err != nil {
		return "", err
	}

	splitPayload, err := json.Marshal(struct {
		Direction string   `json:"direction"`
		Pane      string   `json:"pane"`
		Argv      []string `json:"argv"`
	}{
		Direction: "right",
		Pane:      leftPane,
		Argv:      buildSidebarArgv(selfBin, absCwd, widthSet, width, target),
	})
	if err != nil {
		return "", fmt.Errorf("marshal herdr pane.split payload: %w", err)
	}

	splitOut, splitErr := splitExecFn(bin, "do", "pane.split", string(splitPayload))
	if splitErr != nil {
		detail := sanitizeSingleLine(strings.TrimSpace(string(splitOut)))
		if detail != "" {
			return "", fmt.Errorf("herdr-app pane.split failed: %w (%s)", splitErr, detail)
		}
		return "", fmt.Errorf("herdr-app pane.split failed: %w", splitErr)
	}

	rightPaneID = extractHerdrPaneID(splitOut)
	if rightPaneID == "" {
		if lsAfterOut, afterErr := splitExecFn(bin, "ls"); afterErr == nil {
			rightPaneID = findNewHerdrPane(lsAfterOut, tabID, leftPane, beforePanes)
		}
	}

	if resizePx > 0 {
		if resizePayload, mErr := json.Marshal(struct {
			Direction string `json:"direction"`
			Pane      string `json:"pane"`
			Px        int    `json:"px"`
		}{
			Direction: "right",
			Pane:      leftPane,
			Px:        resizePx,
		}); mErr == nil {
			_, _ = splitExecFn(bin, "do", "pane.resize", string(resizePayload))
		}
	}

	if focusPayload, mErr := json.Marshal(struct {
		Pane string `json:"pane"`
	}{
		Pane: leftPane,
	}); mErr == nil {
		_, _ = splitExecFn(bin, "do", "pane.focus", string(focusPayload))
	}

	return rightPaneID, nil
}

func closeHerdrPane(paneID string) error {
	paneID = strings.TrimSpace(paneID)
	if paneID == "" {
		return nil
	}
	payload, err := json.Marshal(struct {
		Pane string `json:"pane"`
	}{
		Pane: paneID,
	})
	if err != nil {
		return err
	}
	_, err = splitExecFn(herdrAppBin(), "do", "pane.close", string(payload))
	return err
}
