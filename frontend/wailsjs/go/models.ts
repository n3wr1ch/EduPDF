export namespace main {
	
	export class PreviewResponse {
	    origUrl: string;
	    compUrl: string;
	    origSize: number;
	    compSize: number;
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
	        this.pageCount = source["pageCount"];
	        this.passes = source["passes"];
	        this.usedDPI = source["usedDPI"];
	        this.usedQuality = source["usedQuality"];
	        this.needsRasterFallback = source["needsRasterFallback"];
	    }
	}

}

export namespace pdfcomp {
	
	export class CompressResult {
	    outputPath: string;
	    originalSize: number;
	    compressedSize: number;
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
	
	    static createFrom(source: any = {}) {
	        return new PDFFileInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.name = source["name"];
	        this.size = source["size"];
	        this.pageCount = source["pageCount"];
	    }
	}

}

