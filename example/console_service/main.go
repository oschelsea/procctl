// 控制台服务示例：用于演示进程控制器的启停与崩溃重启。
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	name := "ConsoleService"
	if len(os.Args) > 1 {
		name = os.Args[1]
	}

	fmt.Println("======================================")
	fmt.Println(" " + name + " Starting")
	fmt.Println("======================================")
	fmt.Printf("PID: %d\n", os.Getpid())
	fmt.Println("Start Time: " + time.Now().Format("2006-01-02 15:04:05"))
	fmt.Println("Press Ctrl+C to stop the service")
	fmt.Println("======================================")
	fmt.Println()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	counter := 0
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-sigCh:
			fmt.Println("\n======================================")
			fmt.Println(" " + name + " Stopping")
			fmt.Println("Stop Time: " + time.Now().Format("2006-01-02 15:04:05"))
			fmt.Println("======================================")
			return
		case <-ticker.C:
			counter++
			fmt.Printf("[%d] %s is running... %s\n", counter, name, time.Now().Format("2006-01-02 15:04:05"))
		}
	}
}
