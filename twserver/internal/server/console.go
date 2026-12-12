package server

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Console runs an interactive command loop reading from stdin.
// Supported commands: start, stop, pause, resume, quit, results.
func (s *Server) Console() {
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("=== Territory Wars Console ===")
	fmt.Println("Commands: start, stop, pause, resume, results, quit")
	fmt.Println("====================================================")

	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			// stdin is gone: no command and no Enter can ever arrive. Tell
			// the server so that a later game over stops the match instead
			// of waiting for a keypress forever, and handle the case where
			// the game is already over (twserver/AGENTS §15.5).
			s.markStdinClosed()
			if s.engine.IsGameOver() {
				log.Printf("Console stdin closed while the game is over — stopping the server.")
				s.StopGame()
				log.Printf("Server stopped. Waiting for start.")
			}
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			// Console is the sole stdin owner (twserver/AGENTS §15.5):
			// Enter while the game is over stops the server. Before game
			// over an empty line does nothing. If the game was already
			// stopped via the API, IsGameOver() is false and Enter is a
			// no-op — matching the previous "already stopped" behavior.
			if s.engine.IsGameOver() {
				log.Printf("Stopping server...")
				s.StopGame()
				log.Printf("Server stopped. Waiting for start.")
			}
			continue
		}

		switch strings.ToLower(line) {
		case "start":
			if err := s.canStartGame(); err != nil {
				log.Printf("Start command rejected: %v", err)
				continue
			}
			started, err := s.StartGame()
			if err != nil {
				// Finished match: Enter (or stop) resets it first (audit #32).
				fmt.Printf("Start rejected: %v\n", err)
			} else if started {
				fmt.Println("Game started.")
			} else {
				fmt.Println("Game already started.")
			}
		case "stop":
			fmt.Println("Stopping game...")
			s.StopGame()
			fmt.Println("Game stopped. Waiting for start.")
		case "pause":
			fmt.Println("Pausing game...")
			s.Pause()
			fmt.Println("Game paused.")
		case "resume":
			fmt.Println("Resuming game...")
			s.Resume()
			fmt.Println("Game resumed.")
		case "results":
			s.printResults()
		case "quit":
			fmt.Println("Shutting down...")
			s.Shutdown()
			os.Exit(0)
		default:
			fmt.Printf("Unknown command: %s (try: start, stop, pause, resume, results, quit)\n", line)
		}
	}
}

// printResults prints the leaderboard and game results to stdout and saves to a file.
func (s *Server) printResults() {
	lb := s.engine.Leaderboard()
	if len(lb) == 0 {
		fmt.Println("No players registered.")
		return
	}

	// Build the text output.
	var sb strings.Builder
	sb.WriteString("=== Game Results ===\n")
	sb.WriteString(fmt.Sprintf("%-4s %-20s %-8s %-8s %-10s\n", "Rank", "Name", "Score", "Alive", "Connected"))
	sb.WriteString(strings.Repeat("-", 55) + "\n")
	for i, p := range lb {
		alive := "yes"
		if p.Eliminated {
			alive = "no"
		}
		conn := "yes"
		if !p.Connected {
			conn = "no"
		}
		sb.WriteString(fmt.Sprintf("%-4d %-20s %-8d %-8s %-10s\n", i+1, p.Name, p.Score, alive, conn))
	}
	sb.WriteString("\n")
	text := sb.String()

	// Print to stdout.
	fmt.Print(text)

	// Save to file: results.YYMMDD.HHMM.txt (layout "060102.1504")
	ts := time.Now().Local().Format("060102.1504")
	filename := fmt.Sprintf("results.%s.txt", ts)
	dir := s.config.ResultsDir
	if dir == "" {
		dir = "results"
	}
	path := filepath.Join(dir, filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Printf("Warning: failed to create results dir %s: %v", dir, err)
		return
	}
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		log.Printf("Warning: failed to save results to %s: %v", path, err)
		return
	}
	log.Printf("Results saved to %s", path)
}
