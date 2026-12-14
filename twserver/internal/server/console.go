package server

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// Console runs an interactive command loop reading from stdin.
// Supported commands: start, stop, pause, resume, quit, results.

// consoleExit is the exit function used by "quit". Tests replace it to
// observe the shutdown sequence without killing the test binary.
var consoleExit = os.Exit

func (s *Server) Console() {
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("=== Territory Wars Console ===")
	fmt.Println("====================================================")

	for {
		// The command list is re-printed before every input wait:
		// in the Windows Terminal server tab the game logs scroll
		// the startup banner away long before the operator types the next
		// command (e.g. the Enter press after game over).
		fmt.Println("Commands: start, stop, pause, resume, results, quit")
		fmt.Print("> ")
		if !scanner.Scan() {
			// stdin is gone: no command and no Enter can ever arrive. Tell
			// the server so that a later game over stops the match instead
			// of waiting for a keypress forever, and handle the case where
			// the game is already over (twserver/AGENTS §15.5).
			s.markStdinClosed()
			if s.engine.IsGameOver() {
				log.Printf("Console stdin closed while the game is over — stopping the game.")
				s.StopGame()
				log.Printf("Game stopped. Waiting for start.")
			}
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			// Console is the sole stdin owner (twserver/AGENTS §15.5):
			// Enter while the game is over stops the game (StopGame) and
			// puts the server back into the waiting-for-start state — the
			// process keeps running. Before game over an
			// empty line does nothing. If the game was already stopped via
			// the API, IsGameOver() is false and Enter is a no-op —
			// matching the previous "already stopped" behavior.
			if s.engine.IsGameOver() {
				log.Printf("Stopping game...")
				s.StopGame()
				log.Printf("Game stopped. Waiting for start.")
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
				// Finished match: Enter (or stop) resets it first.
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
			// Single results table lives in RoundManager — the
			// console must not keep a second implementation with different
			// columns and its own file-writing logic. ShowResults prints the
			// table and routes the record file through the shared save
			// contract, so repeated presses leave one record per match;
			// while the match is still running the command only
			// prints, the record belongs to the finished match.
			if len(s.engine.Leaderboard()) == 0 {
				fmt.Println("No players registered.")
			} else {
				s.rounds.ShowResults()
			}
		case "quit":
			fmt.Println("Shutting down...")
			s.Shutdown()
			// The process owner's teardown (drain HTTP, close the log
			// file) runs between the game shutdown and the exit — a bare
			// os.Exit cut in-flight HTTP/SSE responses and left the log
			// tail unwritten.
			s.runShutdownHook()
			consoleExit(0)
		default:
			fmt.Printf("Unknown command: %s (try: start, stop, pause, resume, results, quit)\n", line)
		}
	}
}

// WatchHeadlessShutdown is the headless replacement for the console "quit"
// command (twserver/AGENTS §15.9). With stdin closed (nohup, /dev/null) no
// command can ever be typed, so the process would have no graceful stop:
// SIGQUIT/SIGKILL skip the shutdown sequence and leave a running match
// without its record. The watcher receives SIGINT/SIGTERM for the whole
// process lifetime — while the console is interactive the signals are
// dropped (the server must survive harness process-group kills, §5.5), and
// from the moment the console has given up on stdin they run the quit
// sequence instead.
func (s *Server) WatchHeadlessShutdown() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	s.watchShutdownSignals(ch)
}

// watchShutdownSignals consumes signals until the channel closes and runs
// the quit sequence (Server.Shutdown, the process-owner hook, exit) as soon
// as stdin is known to be closed. Split out so tests can drive it with a
// channel instead of real process signals.
func (s *Server) watchShutdownSignals(ch <-chan os.Signal) {
	for sig := range ch {
		if !s.stdinIsClosed() {
			continue // interactive console: ignore, survive harness kills
		}
		log.Printf("Received %s with console stdin closed — shutting down.", sig)
		fmt.Println("Shutting down...")
		s.Shutdown()
		s.runShutdownHook()
		consoleExit(0)
		return // consoleExit returns only in tests; production never gets here
	}
}
