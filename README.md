# 轻量级对象存储服务

一个简化版的类 MinIO 对象存储服务，使用 Go 标准库编写。

## 启动服务

```bash
go run main.go -data ./storage -port 9000
```

参数说明：
- `-data`: 数据存储目录，默认 `./storage`
- `-port`: 服务监听端口，默认 `9000`

## API 接口

### Bucket 管理

#### 列举所有 Bucket
```
GET /
```
响应:
```json
{
  "buckets": ["bucket1", "bucket2"]
}
```

#### 创建 Bucket
```
PUT /{bucket}
```

#### 删除 Bucket
```
DELETE /{bucket}
```
注意: Bucket 必须为空才能删除

### 对象操作

#### 上传对象
```
PUT /{bucket}/{object}
```
请求头:
- `Content-Type`: 对象内容类型
- `Content-MD5`: (可选) 对象内容的 MD5 十六进制值，用于校验
- `X-Amz-Meta-*`: (可选) 自定义元数据

响应头:
- `ETag`: 对象的 MD5 值

#### 下载对象
```
GET /{bucket}/{object}
```
请求头:
- `Range`: (可选) 范围请求，格式 `bytes=start-end`

响应头:
- `ETag`: 对象的 MD5 值
- `Content-Type`: 内容类型
- `Content-Length`: 内容长度
- `Last-Modified`: 上传时间
- `X-Amz-Meta-*`: 自定义元数据

#### 获取对象元信息
```
HEAD /{bucket}/{object}
```
响应头同上，无响应体

#### 删除对象
```
DELETE /{bucket}/{object}
```

#### 列举对象
```
GET /{bucket}?prefix=&marker=&max-keys=1000
```
参数:
- `prefix`: (可选) 前缀过滤
- `marker`: (可选) 分页标记
- `max-keys`: (可选) 最大返回数量，默认 1000

响应:
```json
{
  "objects": ["obj1", "obj2"],
  "isTruncated": false
}
```

### 分块上传

#### 初始化分块上传
```
POST /{bucket}/{object}?uploads
```
响应:
```json
{
  "uploadId": "upload-id"
}
```

#### 上传分块
```
PUT /{bucket}/{object}?uploadId={uploadId}&partNumber={partNumber}
```
响应头:
- `ETag`: 分块的 MD5 值

#### 完成分块上传
```
POST /{bucket}/{object}?uploadId={uploadId}
```
请求体:
```json
{
  "parts": [
    {"partNumber": 1, "etag": "md5-1"},
    {"partNumber": 2, "etag": "md5-2"}
  ]
}
```
响应:
```json
{
  "etag": "final-md5"
}
```

## 数据存储结构

```
storage/
├── .multipart/        # 分块上传临时目录
├── bucket1/
│   ├── object1
│   ├── object1.meta   # 元数据 JSON 文件
│   └── path/
│       ├── object2
│       └── object2.meta
└── bucket2/
```

元数据文件格式:
```json
{
  "size": 1024,
  "content_type": "text/plain",
  "md5": "abc123...",
  "upload_time": "2024-01-01T00:00:00Z",
  "metadata": {
    "key": "value"
  }
}
```
