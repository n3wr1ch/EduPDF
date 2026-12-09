export namespace main {
	export class BatchOutputPlan {
	    outputDir: string;
	    outputPaths: string[];
	    usedSubfolder: boolean;

	    static createFrom(source: any = {}) {
	        return new BatchOutputPlan(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.outputDir = source["outputDir"];
	        this.outputPaths = source["outputPaths"] ?? [];
	        this.usedSubfolder = source["usedSubfolder"];
	    }
	}

	export class ExcludedFile {
	    path: string;
	    message: string;

	    static createFrom(source: any = {}) {
	        return new ExcludedFile(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.message = source["message"];
	    }
	}

	export class FileInspection {
	    files: pdfcomp.PDFFileInfo[];
	    warnings: string[];
	    excluded?: ExcludedFile[];

	    static createFrom(source: any = {}) {
	        return new FileInspection(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.files = (source["files"] ?? []).map(pdfcomp.PDFFileInfo.createFrom);
	        this.warnings = source["warnings"] ?? [];
	        this.excluded = source["excluded"]?.map(ExcludedFile.createFrom);
	    }
	}
	
	export class PreviewResponse {
	    origUrl: string;
	    compUrl: string;
	    origSize: number;
	    compSize: number;
	    targetBytes: number;
	    pageCount: number;
	    passes: number;
	    usedDPI: number;
	    usedQuality: number;
	    needsRasterFallback: boolean;
	
	    static createFrom(source: any = {}) {
	        return new PreviewResponse(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.origUrl = source["origUrl"];
	        this.compUrl = source["compUrl"];
	        this.origSize = source["origSize"];
	        this.compSize = source["compSize"];
	        this.targetBytes = source["targetBytes"];
	        this.pageCount = source["pageCount"];
	        this.passes = source["passes"];
	        this.usedDPI = source["usedDPI"];
	        this.usedQuality = source["usedQuality"];
	        this.needsRasterFallback = source["needsRasterFallback"];
	    }
	}

	export class SelectiveRasterResult {
	    saved: boolean;
	    result?: pdfcomp.CompressResult;
	    reason: string;

	    static createFrom(source: any = {}) {
	        return new SelectiveRasterResult(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.saved = source["saved"];
	        this.result = source["result"] ? pdfcomp.CompressResult.createFrom(source["result"]) : undefined;
	        this.reason = source["reason"];
	    }
	}

}

export namespace pdfcomp {

	export class PageDim {
	    widthPt: number;
	    heightPt: number;

	    static createFrom(source: any = {}) {
	        return new PageDim(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.widthPt = source["widthPt"];
	        this.heightPt = source["heightPt"];
	    }
	}
	
	export class CompressResult {
	    outputPath: string;
	    originalSize: number;
	    compressedSize: number;
	    targetBytes: number;
	    pageCount: number;
	    passes: number;
	    usedDPI: number;
	    usedQuality: number;
	    needsRasterFallback: boolean;
	    engine: string;
	
	    static createFrom(source: any = {}) {
	        return new CompressResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.outputPath = source["outputPath"];
	        this.originalSize = source["originalSize"];
	        this.compressedSize = source["compressedSize"];
	        this.targetBytes = source["targetBytes"];
	        this.pageCount = source["pageCount"];
	        this.passes = source["passes"];
	        this.usedDPI = source["usedDPI"];
	        this.usedQuality = source["usedQuality"];
	        this.needsRasterFallback = source["needsRasterFallback"];
	        this.engine = source["engine"];
	    }
	}
	export class PDFFileInfo {
	    path: string;
	    name: string;
	    size: number;
	    pageCount: number;
	    kind: string;
	
	    static createFrom(source: any = {}) {
	        return new PDFFileInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.name = source["name"];
	        this.size = source["size"];
	        this.pageCount = source["pageCount"];
	        this.kind = source["kind"];
	    }
	}

	export class RasterPagePlan {
	    mode: string;
	    pages: number[];
	    pageCount: number;
	    nativeSize: number;
	    targetBytes: number;
	    pageBudgetBytes: number;
	    sharedRatio: number;
	    reason: string;

	    static createFrom(source: any = {}) {
	        return new RasterPagePlan(source);
	    }

	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.mode = source["mode"];
	        this.pages = source["pages"] ?? [];
	        this.pageCount = source["pageCount"];
	        this.nativeSize = source["nativeSize"];
	        this.targetBytes = source["targetBytes"];
	        this.pageBudgetBytes = source["pageBudgetBytes"];
	        this.sharedRatio = source["sharedRatio"];
	        this.reason = source["reason"];
	    }
	}

}

export namespace updater {
	
	export class UpdateInfo {
	    currentVersion: string;
	    latestVersion: string;
	    available: boolean;
	    releaseName: string;
	    releaseNotes: string;
	    publishedAt: string;
	    releaseUrl: string;
	    assetName: string;
	    assetUrl: string;
	    assetSize: number;
	    assetDigest: string;
	    checksumUrl: string;
	
	    static createFrom(source: any = {}) {
	        return new UpdateInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.currentVersion = source["currentVersion"];
	        this.latestVersion = source["latestVersion"];
	        this.available = source["available"];
	        this.releaseName = source["releaseName"];
	        this.releaseNotes = source["releaseNotes"];
	        this.publishedAt = source["publishedAt"];
	        this.releaseUrl = source["releaseUrl"];
	        this.assetName = source["assetName"];
	        this.assetUrl = source["assetUrl"];
	        this.assetSize = source["assetSize"];
	        this.assetDigest = source["assetDigest"];
	        this.checksumUrl = source["checksumUrl"];
	    }
	}

}

