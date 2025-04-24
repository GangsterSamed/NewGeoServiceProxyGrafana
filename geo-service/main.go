package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

var ctx = context.Background()

var httpClient = &http.Client{
	Timeout: 5 * time.Second,
}

var (
	// Метрики HTTP запросов
	httpRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Count of HTTP requests",
		},
		[]string{"method", "path", "status"},
	)

	httpDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Duration of HTTP requests",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path"},
	)

	// Метрики кэша
	cacheHits = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "cache_hits_total",
			Help: "Count of cache hits",
		},
		[]string{"operation"},
	)

	cacheDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "cache_operation_duration_seconds",
			Help:    "Cache operation duration",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"operation"},
	)

	// Метрики базы данных
	dbDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "db_operation_duration_seconds",
			Help:    "Database operation duration",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"operation"},
	)

	// Метрики внешних API
	externalApiDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "external_api_duration_seconds",
			Help:    "External API call duration",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"endpoint"},
	)
)

func init() {
	prometheus.MustRegister(
		httpRequests,
		httpDuration,
		cacheHits,
		cacheDuration,
		dbDuration,
		externalApiDuration,
	)
}

type GeoService struct {
	client *redis.Client
}

func NewGeoService(client *redis.Client) *GeoService {
	return &GeoService{client: client}
}

func (g *GeoService) AddCities() error {
	timer := prometheus.NewTimer(dbDuration.WithLabelValues("add_cities"))
	defer timer.ObserveDuration()

	return g.client.GeoAdd(ctx, "cities", &redis.GeoLocation{
		Name:      "Palermo",
		Longitude: 13.361389,
		Latitude:  38.115556,
	}, &redis.GeoLocation{
		Name:      "Catania",
		Longitude: 15.087269,
		Latitude:  37.502669,
	}).Err()
}

func (g *GeoService) GetDistance(city1, city2 string) (float64, error) {
	timer := prometheus.NewTimer(dbDuration.WithLabelValues("get_distance"))
	defer timer.ObserveDuration()

	return g.client.GeoDist(ctx, "cities", city1, city2, "km").Result()
}

func (g *GeoService) GetNearbyPoints(lon, lat float64, radius float64) ([]redis.GeoLocation, error) {
	timer := prometheus.NewTimer(dbDuration.WithLabelValues("get_nearby_points"))
	defer timer.ObserveDuration()

	return g.client.GeoRadius(ctx, "cities", lon, lat, &redis.GeoRadiusQuery{
		Radius:    radius,
		Unit:      "km",
		WithCoord: true,
		Sort:      "ASC",
	}).Result()
}

type GeoProxy struct {
	service *GeoService
	client  *redis.Client
	ttl     time.Duration
}

func NewGeoProxy(service *GeoService, client *redis.Client, ttl time.Duration) *GeoProxy {
	return &GeoProxy{
		service: service,
		client:  client,
		ttl:     ttl,
	}
}

func (p *GeoProxy) GetDistance(city1, city2 string) (float64, error) {
	start := time.Now()
	defer func() {
		cacheDuration.WithLabelValues("get_distance").Observe(time.Since(start).Seconds())
	}()

	key := fmt.Sprintf("dist:%s:%s", city1, city2)
	val, err := p.client.Get(ctx, key).Result()
	if err == nil {
		cacheHits.WithLabelValues("get_distance").Inc()
		var dist float64
		if err := json.Unmarshal([]byte(val), &dist); err == nil {
			return dist, nil
		}
	}

	dist, err := p.service.GetDistance(city1, city2)
	if err != nil {
		return 0, err
	}

	data, _ := json.Marshal(dist)
	p.client.Set(ctx, key, data, p.ttl)
	return dist, nil
}

func (p *GeoProxy) GetNearbyPoints(lon, lat float64, radius float64) ([]redis.GeoLocation, error) {
	start := time.Now()
	defer func() {
		cacheDuration.WithLabelValues("get_nearby_points").Observe(time.Since(start).Seconds())
	}()

	key := fmt.Sprintf("nearby:%.3f:%.3f:%.1f", lon, lat, radius)
	val, err := p.client.Get(ctx, key).Result()
	if err == nil {
		cacheHits.WithLabelValues("get_nearby_points").Inc()
		var points []redis.GeoLocation
		if err := json.Unmarshal([]byte(val), &points); err == nil {
			return points, nil
		}
	}

	points, err := p.service.GetNearbyPoints(lon, lat, radius)
	if err != nil {
		return nil, err
	}

	data, _ := json.Marshal(points)
	p.client.Set(ctx, key, data, p.ttl)
	return points, nil
}

func (p *GeoProxy) handleNearby(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := http.StatusOK
	defer func() {
		httpDuration.WithLabelValues(r.Method, r.URL.Path).Observe(time.Since(start).Seconds())
		httpRequests.WithLabelValues(r.Method, r.URL.Path, strconv.Itoa(status)).Inc()
	}()

	lat := r.URL.Query().Get("lat")
	lon := r.URL.Query().Get("lon")
	radius := r.URL.Query().Get("radius")

	latitude, err := strconv.ParseFloat(lat, 64)
	if err != nil {
		status = http.StatusBadRequest
		http.Error(w, "Invalid latitude", status)
		return
	}

	longitude, err := strconv.ParseFloat(lon, 64)
	if err != nil {
		status = http.StatusBadRequest
		http.Error(w, "Invalid longitude", status)
		return
	}

	radiusValue, err := strconv.ParseFloat(radius, 64)
	if err != nil {
		status = http.StatusBadRequest
		http.Error(w, "Invalid radius", status)
		return
	}

	points, err := p.GetNearbyPoints(longitude, latitude, radiusValue)
	if err != nil {
		status = http.StatusInternalServerError
		http.Error(w, "Error getting nearby points", status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(points); err != nil {
		status = http.StatusInternalServerError
		http.Error(w, "Error encoding response", status)
	}
}

func (p *GeoProxy) handleDistance(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := http.StatusOK
	defer func() {
		httpDuration.WithLabelValues(r.Method, r.URL.Path).Observe(time.Since(start).Seconds())
		httpRequests.WithLabelValues(r.Method, r.URL.Path, strconv.Itoa(status)).Inc()
	}()

	city1 := r.URL.Query().Get("city1")
	city2 := r.URL.Query().Get("city2")

	dist, err := p.GetDistance(city1, city2)
	if err != nil {
		status = http.StatusInternalServerError
		http.Error(w, "Error getting distance", status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]float64{"distance": dist}); err != nil {
		status = http.StatusInternalServerError
		http.Error(w, "Error encoding response", status)
	}
}

func main() {
	client := redis.NewClient(&redis.Options{
		Addr: "redis:6379",
	})

	service := NewGeoService(client)
	if err := service.AddCities(); err != nil {
		log.Fatalf("Ошибка при добавлении городов: %v", err)
	}

	proxy := NewGeoProxy(service, client, 10*time.Second)

	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Маршрут для метрик Prometheus
	r.Get("/distance", proxy.handleDistance)
	r.Handle("/metrics", promhttp.Handler())

	// PPROF защищённый роут
	r.Route("/mycustompath/pprof", func(r chi.Router) {
		r.Use(basicAuthMiddleware)

		r.Get("/allocs", http.HandlerFunc(pprof.Handler("allocs").ServeHTTP))
		r.Get("/block", http.HandlerFunc(pprof.Handler("block").ServeHTTP))
		r.Get("/cmdline", http.HandlerFunc(pprof.Cmdline))
		r.Get("/goroutine", http.HandlerFunc(pprof.Handler("goroutine").ServeHTTP))
		r.Get("/heap", http.HandlerFunc(pprof.Handler("heap").ServeHTTP))
		r.Get("/mutex", http.HandlerFunc(pprof.Handler("mutex").ServeHTTP))
		r.Get("/profile", http.HandlerFunc(pprof.Profile))
		r.Get("/threadcreate", http.HandlerFunc(pprof.Handler("threadcreate").ServeHTTP))
		r.Get("/trace", http.HandlerFunc(pprof.Trace))
		r.Get("/debug/pprof/goroutine", http.HandlerFunc(pprof.Handler("goroutine").ServeHTTP))
	})

	// Эндпоинт для получения ближайших городов
	r.Get("/nearby", proxy.handleNearby)

	// 1. Первый вызов — из базы
	dist, _ := proxy.GetDistance("Palermo", "Catania")
	fmt.Printf("Расстояние: %.2f км\n", dist)

	// 2. Повторный вызов — из кэша
	dist2, _ := proxy.GetDistance("Palermo", "Catania")
	fmt.Printf("Кэшированное расстояние: %.2f км\n", dist2)

	// 3. Ближайшие точки — из базы
	points, _ := proxy.GetNearbyPoints(15, 37, 100)
	fmt.Println("Города рядом:")
	for _, p := range points {
		fmt.Printf("- %s (%.5f, %.5f)\n", p.Name, p.Longitude, p.Latitude)
	}

	server := &http.Server{
		Addr:         ":8080",
		Handler:      r,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Println("Сервер запущен на :8080")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("Ошибка сервера:", err)
		}
	}()

	<-stop
	log.Println("Завершение работы сервера...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Fatalf("Ошибка при завершении: %v", err)
	}

	log.Println("Сервер успешно остановлен")
}

// --- Авторизация ---
func basicAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "admin" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
