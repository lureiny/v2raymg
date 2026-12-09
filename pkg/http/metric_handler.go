package http

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	prometheusdesc "github.com/lureiny/v2raymg/pkg/http/prometheus_desc"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const metricsScrapeTimeout = 3 * time.Second

type MetricHandler struct{ HttpHandlerImp }

func prometheusHandler(metricHandler *MetricHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		parasMap := metricHandler.parseParam(c)
		nodes := metricHandler.getHttpServer().GetTargetNodes(parasMap["target"])
		if len(nodes) == 0 {
			log.Error("no available node for metrics")
			c.JSON(http.StatusBadGateway, gin.H{"code": http.StatusBadGateway, "msg": "no available node"})
			return
		}
		token := metricHandler.getHttpServer().GetClusterToken()
		rpcClient := client.NewEndNodeClient(nodes, metricHandler.getHttpServer().GetLocalNode())
		if rpcClient == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "local node not initialized"})
			return
		}

		// Build a fresh registry and collectors per scrape so concurrent requests
		// (e.g. distinct ?target= queries) cannot clobber each other's metrics or
		// drop drained traffic deltas.
		reg := prometheus.NewRegistry()
		trafficDesc := prometheusdesc.NewV2raymgTrafficDesc()
		pingDesc := prometheusdesc.NewPingDesc()
		nodeMetricDesc := prometheusdesc.NewNodeMetricDesc()
		if err := reg.Register(trafficDesc); err != nil {
			log.Error("register traffic metric desc failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": err.Error()})
			return
		}
		if err := reg.Register(pingDesc); err != nil {
			log.Error("register ping metric desc failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": err.Error()})
			return
		}
		if err := reg.Register(nodeMetricDesc); err != nil {
			log.Error("register node metric desc failed", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": err.Error()})
			return
		}

		ctx, cancel := context.WithTimeout(c.Request.Context(), metricsScrapeTimeout)
		defer cancel()
		wg := &sync.WaitGroup{}
		wg.Add(3)
		go func() {
			defer wg.Done()
			trafficDesc.Update(ctx, rpcClient, token)
		}()
		go func() {
			defer wg.Done()
			pingDesc.Update(ctx, rpcClient, token)
		}()
		go func() {
			defer wg.Done()
			nodeMetricDesc.Update(ctx, rpcClient, token)
		}()
		wg.Wait()

		promhttp.HandlerFor(reg,
			promhttp.HandlerOpts{
				ErrorHandling: promhttp.ContinueOnError,
			}).ServeHTTP(c.Writer, c.Request)
	}
}

func (handler *MetricHandler) parseParam(c *gin.Context) map[string]string {
	parasMap := map[string]string{}
	parasMap["target"] = getTargetFromQuery(c)
	return parasMap
}

func (handler *MetricHandler) handlerFunc(c *gin.Context) {}

func (handler *MetricHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{
		getAuthHandlerFunc(handler.httpServer),
		prometheusHandler(handler),
	}
}

func (handler *MetricHandler) getRelativePath() string {
	return "/api/metrics"
}

func (handler *MetricHandler) help() string {
	return `/api/metrics
	GET 返回 Prometheus 格式的监控指标（流量/ping/节点系统指标）
	可选 query 参数: target=<节点名|node_id|all>（不填默认 "all"，聚合所有节点）
	需要认证: 仅支持 X-Token Header（不接受 JWT）`
}

func RegisterPrometheus(s *HttpServer) {
	s.RegisterHandler(&MetricHandler{}, "GET")
}
