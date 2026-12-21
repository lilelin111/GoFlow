package main

import (
	"context"
	"errors"
	"fmt"
	"goflow/internal/httpapi"
	"goflow/internal/scheduler"
	"goflow/internal/store"
	"goflow/internal/worker"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func env(key string, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

// run 完成整个项目的初始化和运行。
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	//slog 输出结构化文本日志
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	//程序先从操作系统的环境变量中读取 DATABASE_URL；如果读取不到，就使用括号里的本地 PostgreSQL 地址作为默认连接地址
	dsn := env(
		"DATABASE_URL",
		"postgres://postgres:postgres@localhost:5432/goflow?sslmode=disable",
	)
	//创建PostgreSQL连接池
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create database pool : %w", err)
	}
	defer db.Close()
	if err1 := db.Ping(ctx); err1 != nil {
		return fmt.Errorf("ping database : %w", err1)
	}
	//数据层
	dataStore := store.New(db)
	//HTTP请求
	api := httpapi.New(dataStore)
	//扫描Cron 并定期创建工作流运行记录
	cronScheduler := scheduler.New(dataStore, logger)
	//每个WORKER使用的ID
	hostname, _ := os.Hostname()
	workerID := fmt.Sprintf(
		"%s-%d",
		hostname,
		time.Now().UnixNano(),
	)
	//领取任务并执行
	taskWorker := worker.New(dataStore, workerID, logger)
	//http Servers
	server := &http.Server{
		Addr:              env("SERVER_ADDR", ":8080"),
		Handler:           api.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	//等待scheduler 和 Worker完全停止
	var wg sync.WaitGroup
	wg.Add(2)
	//schedule在后台运行
	go func() {
		defer wg.Done()
		cronScheduler.Run(ctx)
	}()
	//worker在后台
	go func() {
		defer wg.Done()
		taskWorker.Run(ctx)
	}()
	//后台启动HTTP服务，并用channel 返回错误
	serverErr := make(chan error, 1)
	go func() {
		logger.Info(
			"http server started",
			"addr", server.Addr,
			"worker_id", workerID,
		)
		serverErr <- server.ListenAndServe()
	}()
	// 同时等待 HTTP Server 错误和退出信号
	select {
	case err3 := <-serverErr:
		if err3 != nil && !errors.Is(err, http.ErrServerClosed) {
			stop()
			return fmt.Errorf("http server : %w", err3)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}
	// 给 HTTP Server 最多 5 秒完成正在处理的请求。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err4 := server.Shutdown(shutdownCtx); err4 != nil {
		logger.Error("http shutdown  failed ", "error", err4)
	}
	wg.Wait()
	logger.Info("server stopped")
	return nil
}
