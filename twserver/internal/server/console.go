package server

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strings"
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
			// Single results table lives in RoundManager (audit #83) — the
			// console must not keep a second implementation with different
			// columns and its own file-writing logic. ShowResults prints the
			// table and routes the record file through the shared save
			// contract, so repeated presses leave one record per match
			// (audit #151).
			if len(s.engine.Leaderboard()) == 0 {
				fmt.Println("No players registered.")
			} else {
				s.rounds.ShowResults()
			}
		case "quit":
			fmt.Println("Shutting down...")
			s.Shutdown()
			os.Exit(0)
		default:
			fmt.Printf("Unknown command: %s (try: start, stop, pause, resume, results, quit)\n", line)
		}
	}
}
