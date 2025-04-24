# Используем официальный образ Go как базовый
FROM golang:1.23-alpine as builder

# Устанавливаем рабочую директорию внутри контейнера
WORKDIR /app

# Копируем исходники приложения в рабочую директорию
COPY . .

# Скачиваем все зависимости
RUN go mod tidy

# Собираем приложение
RUN go build -o main

# Этап исполнения
FROM alpine:latest

WORKDIR /root/

# Копируем бинарник из builder
COPY --from=builder /app/main .

# Открываем порт 8080
EXPOSE 8080

# Устанавливаем клиент Redis (к примеру, чтобы подключаться к Redis из контейнера)
RUN apk add --no-cache redis

# Запускаем приложение
CMD ["./main"]

